package mcpauth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

const testSecret = "super-secret-klyra-oauth-signing-key-32bytes!"

func newTestMux(t *testing.T, cfg Config) (*http.ServeMux, *Provider) {
	t.Helper()
	if cfg.PublicOrigin == "" {
		cfg.PublicOrigin = "https://klyra.opendi.com"
	}
	if cfg.SigningSecret == "" {
		cfg.SigningSecret = testSecret
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mux := http.NewServeMux()
	p.RegisterRoutes(mux)
	mux.Handle("/mcp", p.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	})))
	return mux, p
}

func pkcePair(verifier string) (string, string) {
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

var handleRe = regexp.MustCompile(`name="handle" value="([^"]+)"`)

func TestUnauthenticatedMCPReturns401WithResourceMetadata(t *testing.T) {
	mux, _ := newTestMux(t, Config{})

	for _, method := range []string{http.MethodPost, http.MethodGet} {
		req := httptest.NewRequest(method, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s /mcp: status = %d, want 401", method, rec.Code)
		}
		wwwAuth := rec.Header().Get("WWW-Authenticate")
		want := `Bearer resource_metadata="https://klyra.opendi.com/.well-known/oauth-protected-resource"`
		if wwwAuth != want {
			t.Fatalf("%s /mcp: WWW-Authenticate = %q, want %q", method, wwwAuth, want)
		}
	}
}

func TestDiscoveryMetadataEndpoints(t *testing.T) {
	mux, _ := newTestMux(t, Config{})

	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", path, rec.Code)
		}
		var doc map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatalf("GET %s: invalid JSON: %v", path, err)
		}
		if doc["resource"] != "https://klyra.opendi.com/mcp" {
			t.Errorf("GET %s: resource = %v", path, doc["resource"])
		}
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET auth-server metadata: status = %d", rec.Code)
	}
	var as map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &as); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if as["issuer"] != "https://klyra.opendi.com" ||
		as["authorization_endpoint"] != "https://klyra.opendi.com/authorize" ||
		as["token_endpoint"] != "https://klyra.opendi.com/token" ||
		as["registration_endpoint"] != "https://klyra.opendi.com/register" {
		t.Fatalf("unexpected auth server metadata: %+v", as)
	}
}

func TestFullOAuthFlowAcrossTwoReplicas(t *testing.T) {
	// Two separate Provider instances sharing only the SigningSecret simulate two klyra replicas.
	muxA, _ := newTestMux(t, Config{})
	muxB, _ := newTestMux(t, Config{})

	// 1. Dynamic client registration on replica A.
	regBody := `{"client_name":"Antigravity","redirect_uris":["http://127.0.0.1:43210/callback"],"token_endpoint_auth_method":"none"}`
	regRec := httptest.NewRecorder()
	muxA.ServeHTTP(regRec, httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(regBody)))
	if regRec.Code != http.StatusCreated {
		t.Fatalf("POST /register: status = %d, body = %s", regRec.Code, regRec.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil || regResp.ClientID == "" {
		t.Fatalf("invalid register response: %s", regRec.Body.String())
	}

	// 2. GET /authorize on replica B without Access header -> 401.
	verifier, challenge := pkcePair("abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	authQuery := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"http://127.0.0.1:43210/callback"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"xyz-state"},
		"resource":              {"https://klyra.opendi.com/mcp"},
	}
	unauthRec := httptest.NewRecorder()
	muxB.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/authorize?"+authQuery.Encode(), nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /authorize: status = %d, want 401", unauthRec.Code)
	}

	// 3. GET /authorize on replica B with Cloudflare Access email header -> 200 consent page.
	getAuthReq := httptest.NewRequest(http.MethodGet, "/authorize?"+authQuery.Encode(), nil)
	getAuthReq.Header.Set("Cf-Access-Authenticated-User-Email", "m.feldheim@opendi.com")
	getAuthRec := httptest.NewRecorder()
	muxB.ServeHTTP(getAuthRec, getAuthReq)
	if getAuthRec.Code != http.StatusOK {
		t.Fatalf("GET /authorize: status = %d, body = %s", getAuthRec.Code, getAuthRec.Body.String())
	}
	if !strings.Contains(getAuthRec.Body.String(), "Antigravity") ||
		!strings.Contains(getAuthRec.Body.String(), "m.feldheim@opendi.com") {
		t.Fatalf("consent page missing expected content: %s", getAuthRec.Body.String())
	}
	m := handleRe.FindStringSubmatch(getAuthRec.Body.String())
	if len(m) != 2 {
		t.Fatalf("consent page missing handle input")
	}
	handle := m[1]
	cookies := getAuthRec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != consentCookieName {
		t.Fatalf("expected %s cookie, got %+v", consentCookieName, cookies)
	}

	// 4. POST /authorize without cookie -> 400 CSRF rejection.
	badPost := httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(url.Values{
		"handle":   {handle},
		"decision": {"approve"},
	}.Encode()))
	badPost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badPost.Header.Set("Cf-Access-Authenticated-User-Email", "m.feldheim@opendi.com")
	badPostRec := httptest.NewRecorder()
	muxA.ServeHTTP(badPostRec, badPost)
	if badPostRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /authorize without cookie: status = %d, want 400", badPostRec.Code)
	}

	// 5. POST /authorize on replica A with cookie -> 302 with code & state.
	postAuthReq := httptest.NewRequest(http.MethodPost, "/authorize", strings.NewReader(url.Values{
		"handle":   {handle},
		"decision": {"approve"},
	}.Encode()))
	postAuthReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postAuthReq.Header.Set("Cf-Access-Authenticated-User-Email", "m.feldheim@opendi.com")
	postAuthReq.AddCookie(cookies[0])
	postAuthRec := httptest.NewRecorder()
	muxA.ServeHTTP(postAuthRec, postAuthReq)
	if postAuthRec.Code != http.StatusFound {
		t.Fatalf("POST /authorize: status = %d, body = %s", postAuthRec.Code, postAuthRec.Body.String())
	}
	loc, err := url.Parse(postAuthRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("invalid redirect Location: %v", err)
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "xyz-state" {
		t.Fatalf("unexpected redirect query: %s", loc.RawQuery)
	}

	// 6. POST /token with wrong PKCE verifier -> 400.
	badTokReq := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {"http://127.0.0.1:43210/callback"},
		"client_id":     {regResp.ClientID},
		"code_verifier": {"wrong-verifier-wrong-verifier-wrong-verifier-123456"},
	}.Encode()))
	badTokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badTokRec := httptest.NewRecorder()
	muxB.ServeHTTP(badTokRec, badTokReq)
	if badTokRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /token wrong verifier: status = %d, want 400", badTokRec.Code)
	}

	// 7. POST /token on replica B with valid PKCE verifier -> 200 access + refresh token.
	tokReq := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {"http://127.0.0.1:43210/callback"},
		"client_id":     {regResp.ClientID},
		"code_verifier": {verifier},
		"resource":      {"https://klyra.opendi.com/mcp"},
	}.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	muxB.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("POST /token: status = %d, body = %s", tokRec.Code, tokRec.Body.String())
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(tokRec.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if tokResp.AccessToken == "" || tokResp.RefreshToken == "" || tokResp.TokenType != "Bearer" {
		t.Fatalf("unexpected token response: %+v", tokResp)
	}

	// 8. Replaying the same authorization code on replica B -> 400.
	replayReq := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {"http://127.0.0.1:43210/callback"},
		"client_id":     {regResp.ClientID},
		"code_verifier": {verifier},
	}.Encode()))
	replayReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	replayRec := httptest.NewRecorder()
	muxB.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusBadRequest {
		t.Fatalf("replayed code: status = %d, want 400", replayRec.Code)
	}

	// 9. Call POST /mcp on replica A with Bearer access token -> 200.
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	mcpReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	mcpRec := httptest.NewRecorder()
	muxA.ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusOK {
		t.Fatalf("authenticated POST /mcp: status = %d, body = %s", mcpRec.Code, mcpRec.Body.String())
	}

	// 10. Refresh token on replica A -> new access token works on replica B.
	refReq := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {regResp.ClientID},
	}.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRec := httptest.NewRecorder()
	muxA.ServeHTTP(refRec, refReq)
	if refRec.Code != http.StatusOK {
		t.Fatalf("refresh grant: status = %d, body = %s", refRec.Code, refRec.Body.String())
	}
	var refResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(refRec.Body.Bytes(), &refResp)
	mcpReq2 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
	mcpReq2.Header.Set("Authorization", "Bearer "+refResp.AccessToken)
	mcpRec2 := httptest.NewRecorder()
	muxB.ServeHTTP(mcpRec2, mcpReq2)
	if mcpRec2.Code != http.StatusOK {
		t.Fatalf("POST /mcp with refreshed token: status = %d", mcpRec2.Code)
	}
}

func TestStaticBearerToken(t *testing.T) {
	mux, _ := newTestMux(t, Config{
		StaticTokens: []string{"static-ci-token-123"},
	})

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer static-ci-token-123")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("static token status = %d, want 200", rec.Code)
	}

	bad := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	bad.Header.Set("Authorization", "Bearer wrong-token")
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, bad)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", badRec.Code)
	}
	if !strings.Contains(badRec.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("expected invalid_token error in WWW-Authenticate, got %q", badRec.Header().Get("WWW-Authenticate"))
	}
}

func TestCloudflareAccessJWTVerification(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := base64.RawURLEncoding.EncodeToString(priv.N.Bytes())
		e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.E)).Bytes())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{
				{"kid": "test-kid-1", "kty": "RSA", "n": n, "e": e},
			},
		})
	}))
	defer jwksServer.Close()

	signJWT := func(claims map[string]any) string {
		hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "test-kid-1"})
		pay, _ := json.Marshal(claims)
		signingInput := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pay)
		digest := sha256.Sum256([]byte(signingInput))
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatalf("SignPKCS1v15: %v", err)
		}
		return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	v := newAccessVerifier("opendi.cloudflareaccess.com", "test-aud-tag")
	v.certsURL = jwksServer.URL

	// Valid JWT.
	good := signJWT(map[string]any{
		"iss":   "https://opendi.cloudflareaccess.com",
		"aud":   []string{"test-aud-tag"},
		"exp":   time.Now().Add(5 * time.Minute).Unix(),
		"email": "Michel@opendi.com",
	})
	req := httptest.NewRequest(http.MethodGet, "/authorize", nil)
	req.Header.Set("Cf-Access-Jwt-Assertion", good)
	email, err := v.Authenticate(req)
	if err != nil || email != "michel@opendi.com" {
		t.Fatalf("Authenticate(good) = (%q, %v), want (michel@opendi.com, nil)", email, err)
	}

	// Wrong audience -> error.
	wrongAud := signJWT(map[string]any{
		"iss":   "https://opendi.cloudflareaccess.com",
		"aud":   []string{"other-aud"},
		"exp":   time.Now().Add(5 * time.Minute).Unix(),
		"email": "michel@opendi.com",
	})
	reqWrongAud := httptest.NewRequest(http.MethodGet, "/authorize", nil)
	reqWrongAud.Header.Set("Cf-Access-Jwt-Assertion", wrongAud)
	if _, err := v.Authenticate(reqWrongAud); err == nil {
		t.Fatal("expected error for wrong audience")
	}

	// Expired JWT -> error.
	expired := signJWT(map[string]any{
		"iss":   "https://opendi.cloudflareaccess.com",
		"aud":   []string{"test-aud-tag"},
		"exp":   time.Now().Add(-1 * time.Minute).Unix(),
		"email": "michel@opendi.com",
	})
	reqExpired := httptest.NewRequest(http.MethodGet, "/authorize", nil)
	reqExpired.Header.Set("Cf-Access-Jwt-Assertion", expired)
	if _, err := v.Authenticate(reqExpired); err == nil {
		t.Fatal("expected error for expired JWT")
	}
}
