// Package mcpauth implements a stateless OAuth 2.1 Authorization Server and
// RFC 9728 Protected Resource Metadata layer for Klyra's remote MCP server.
//
// All tokens (dynamically registered client_id, consent handles, authorization
// codes, access tokens, and refresh tokens) are authenticated-encrypted with a
// shared signing secret (AES-256-GCM), so the flow works seamlessly across
// multiple Klyra replicas with no external database.
package mcpauth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	prefixClient       = "klyra_c_"
	prefixConsent      = "klyra_h_"
	prefixAuthCode     = "klyra_ac_"
	prefixAccessToken  = "klyra_at_"
	prefixRefreshToken = "klyra_rt_"

	purposeClient       = "client"
	purposeConsent      = "consent"
	purposeAuthCode     = "code"
	purposeAccessToken  = "access"
	purposeRefreshToken = "refresh"

	consentCookieName = "klyra_oauth_consent"

	defaultAccessTokenTTL  = 1 * time.Hour
	defaultRefreshTokenTTL = 30 * 24 * time.Hour
	consentTTL             = 10 * time.Minute
	authCodeTTL            = 2 * time.Minute
	maxRegisterBodyBytes   = 64 << 10
)

// Config configures the MCP OAuth provider.
type Config struct {
	PublicOrigin     string
	SigningSecret    string
	ResourceName     string
	AccessTeamDomain string
	AccessAUD        string
	StaticTokens     []string
	AccessTokenTTL   time.Duration
	RefreshTokenTTL  time.Duration
}

// Provider serves MCP OAuth 2.1 endpoints and protects the /mcp handler.
type Provider struct {
	origin          string
	resourceURL     string
	metadataURL     string
	resourceName    string
	secureCookie    bool
	sealer          *sealer
	access          *AccessVerifier
	staticTokens    []string
	accessTokenTTL  time.Duration
	refreshTokenTTL time.Duration
	now             func() time.Time

	usedMu    sync.Mutex
	usedCodes map[string]int64 // jti -> exp unix seconds (defense-in-depth against replay)
}

// New constructs a Provider from cfg.
func New(cfg Config) (*Provider, error) {
	origin := strings.TrimSuffix(strings.TrimSpace(cfg.PublicOrigin), "/")
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("mcpauth: invalid public_origin %q", cfg.PublicOrigin)
	}
	sl, err := newSealer(cfg.SigningSecret)
	if err != nil {
		return nil, err
	}

	name := strings.TrimSpace(cfg.ResourceName)
	if name == "" {
		name = "Klyra"
	}
	atTTL := cfg.AccessTokenTTL
	if atTTL <= 0 {
		atTTL = defaultAccessTokenTTL
	}
	rtTTL := cfg.RefreshTokenTTL
	if rtTTL <= 0 {
		rtTTL = defaultRefreshTokenTTL
	}

	var statics []string
	for _, t := range cfg.StaticTokens {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			statics = append(statics, trimmed)
		}
	}

	return &Provider{
		origin:          origin,
		resourceURL:     origin + "/mcp",
		metadataURL:     origin + "/.well-known/oauth-protected-resource",
		resourceName:    name,
		secureCookie:    u.Scheme == "https",
		sealer:          sl,
		access:          newAccessVerifier(cfg.AccessTeamDomain, cfg.AccessAUD),
		staticTokens:    statics,
		accessTokenTTL:  atTTL,
		refreshTokenTTL: rtTTL,
		now:             time.Now,
		usedCodes:       make(map[string]int64),
	}, nil
}

// RegisterRoutes mounts the OAuth discovery, registration, consent, and token
// endpoints on mux.
func (p *Provider) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/.well-known/oauth-protected-resource", p.handleProtectedResourceMetadata)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", p.handleProtectedResourceMetadata)
	mux.HandleFunc("/.well-known/oauth-authorization-server", p.handleAuthServerMetadata)
	mux.HandleFunc("/register", p.handleRegister)
	mux.HandleFunc("/authorize", p.handleAuthorize)
	mux.HandleFunc("/token", p.handleToken)
}

// Wrap protects an MCP http.Handler with OAuth Bearer token verification.
func (p *Provider) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setCORSHeaders(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		token, hasHeader := extractBearerToken(r.Header.Get("Authorization"))
		if !hasHeader || token == "" {
			p.writeUnauthorized(w, "", "missing bearer token")
			return
		}

		if p.verifyBearerToken(token) {
			next.ServeHTTP(w, r)
			return
		}

		p.writeUnauthorized(w, "invalid_token", "invalid or expired access token")
	})
}

func (p *Provider) verifyBearerToken(token string) bool {
	for _, st := range p.staticTokens {
		if subtle.ConstantTimeCompare([]byte(token), []byte(st)) == 1 {
			return true
		}
	}

	var claims accessTokenPayload
	if err := p.sealer.unseal(prefixAccessToken, purposeAccessToken, token, &claims); err != nil {
		return false
	}
	if claims.Iss != p.origin || claims.Aud != p.resourceURL {
		return false
	}
	if claims.Exp <= p.now().Unix() {
		return false
	}
	return claims.Sub != ""
}

func (p *Provider) writeUnauthorized(w http.ResponseWriter, errCode, desc string) {
	log.Printf("mcpauth: unauthorized (%s): %s", errCode, desc)
	challenge := fmt.Sprintf(`Bearer resource_metadata=%q`, p.metadataURL)
	if errCode != "" {
		challenge = fmt.Sprintf(`Bearer error=%q, resource_metadata=%q`, errCode, p.metadataURL)
	}
	w.Header().Set("WWW-Authenticate", challenge)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusUnauthorized, map[string]string{
		"error":             "unauthorized",
		"error_description": desc,
	})
}

// --- Discovery endpoints ---

func (p *Provider) handleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 p.resourceURL,
		"authorization_servers":    []string{p.origin},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            p.resourceName,
	})
}

func (p *Provider) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                p.origin,
		"authorization_endpoint":                p.origin + "/authorize",
		"token_endpoint":                        p.origin + "/token",
		"registration_endpoint":                 p.origin + "/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
	})
}

// --- Dynamic Client Registration (RFC 7591) ---

type clientPayload struct {
	Name         string   `json:"n"`
	RedirectURIs []string `json:"r"`
	AuthMethod   string   `json:"a"`
	IssuedAt     int64    `json:"i"`
}

func (p *Provider) handleRegister(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRegisterBodyBytes))
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "failed to read body")
		return
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 10 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must contain 1 to 10 URIs")
		return
	}
	for _, rawURI := range req.RedirectURIs {
		if !isValidRedirectURI(rawURI) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "unsupported redirect_uri: "+rawURI)
			return
		}
	}

	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "none"
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}

	clientName := strings.TrimSpace(req.ClientName)
	if len(clientName) > 200 {
		clientName = clientName[:200]
	}
	if clientName == "" {
		clientName = "MCP Client"
	}

	now := p.now().Unix()
	clientID, err := p.sealer.seal(prefixClient, purposeClient, clientPayload{
		Name:         clientName,
		RedirectURIs: req.RedirectURIs,
		AuthMethod:   authMethod,
		IssuedAt:     now,
	})
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to register client")
		return
	}

	resp := map[string]any{
		"client_id":                  clientID,
		"client_name":                clientName,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": authMethod,
		"client_id_issued_at":        now,
	}
	if authMethod != "none" {
		resp["client_secret"] = p.sealer.deriveClientSecret(clientID)
		resp["client_secret_expires_at"] = 0
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, resp)
}

// --- Authorization / Consent endpoint (/authorize) ---

type consentHandlePayload struct {
	ClientID      string `json:"c"`
	RedirectURI   string `json:"r"`
	CodeChallenge string `json:"k"`
	State         string `json:"s,omitempty"`
	Scope         string `json:"sc,omitempty"`
	Resource      string `json:"res,omitempty"`
	UserEmail     string `json:"u"`
	Nonce         string `json:"n"`
	Exp           int64  `json:"e"`
}

type authCodePayload struct {
	ClientID      string `json:"c"`
	RedirectURI   string `json:"r"`
	CodeChallenge string `json:"k"`
	Sub           string `json:"u"`
	Scope         string `json:"sc,omitempty"`
	Resource      string `json:"res,omitempty"`
	JTI           string `json:"j"`
	Exp           int64  `json:"e"`
}

const consentStyle = `body{font-family:system-ui,-apple-system,sans-serif;max-width:32rem;margin:3rem auto;padding:0 1rem;line-height:1.5;color:#111}
h1{font-size:1.35rem;margin-bottom:.75rem}dl{margin:1.25rem 0}dt{font-weight:600;font-size:.9rem;color:#555}dd{margin:.2rem 0 .75rem;word-break:break-all}
.warn{border:1px solid #b45309;background:#fffbeb;color:#92400e;padding:.75rem;border-radius:.5rem;margin:1rem 0;font-size:.92rem}
.actions{margin-top:1.5rem;display:flex;gap:.5rem}
button{font:inherit;padding:.6rem 1.2rem;border-radius:.5rem;border:1px solid #444;background:#fff;color:#111;cursor:pointer}
button.primary{background:#111;color:#fff;border-color:#111}`

var consentStyleHash = func() string {
	sum := sha256.Sum256([]byte(consentStyle))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}()

func (p *Provider) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p.handleAuthorizeGet(w, r)
	case http.MethodPost:
		p.handleAuthorizePost(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (p *Provider) handleAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	userEmail, err := p.access.Authenticate(r)
	if err != nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	q := r.URL.Query()
	if q.Get("response_type") != "code" {
		http.Error(w, "unsupported response_type", http.StatusBadRequest)
		return
	}

	clientID := q.Get("client_id")
	var client clientPayload
	if err := p.sealer.unseal(prefixClient, purposeClient, clientID, &client); err != nil {
		http.Error(w, "invalid client_id", http.StatusBadRequest)
		return
	}

	redirectURI := q.Get("redirect_uri")
	if !matchesRegisteredRedirect(redirectURI, client.RedirectURIs) {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}

	codeChallenge := q.Get("code_challenge")
	if codeChallenge == "" || q.Get("code_challenge_method") != "S256" {
		http.Error(w, "PKCE S256 code_challenge is required", http.StatusBadRequest)
		return
	}

	resource := q.Get("resource")
	if resource != "" && !p.isAllowedResource(resource) {
		http.Error(w, "invalid resource", http.StatusBadRequest)
		return
	}

	nonce, err := randomToken(16)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	handle, err := p.sealer.seal(prefixConsent, purposeConsent, consentHandlePayload{
		ClientID:      clientID,
		RedirectURI:   redirectURI,
		CodeChallenge: codeChallenge,
		State:         q.Get("state"),
		Scope:         q.Get("scope"),
		Resource:      resource,
		UserEmail:     userEmail,
		Nonce:         nonce,
		Exp:           p.now().Add(consentTTL).Unix(),
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     consentCookieName,
		Value:    nonce,
		Path:     "/authorize",
		MaxAge:   int(consentTTL.Seconds()),
		HttpOnly: true,
		Secure:   p.secureCookie,
		SameSite: http.SameSiteLaxMode,
	})

	redirectHost, isLoopback := describeRedirect(redirectURI)
	warning := ""
	if isLoopback {
		warning = `<p class="warn">The authorization response will be sent to an application on your own machine. Only continue if you just started it yourself.</p>`
	}

	page := fmt.Sprintf(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Authorize %s</title><style>%s</style></head>
<body><main>
<h1>%s wants to access %s</h1>
<p>Signed in as <strong>%s</strong>. This grants read-only access to Kubernetes and %s diagnostics (monitors, incidents, silences, history, pods, logs, events, nodes, and metrics).</p>
<dl><dt>Redirect target</dt><dd>%s</dd></dl>
%s
<form method="post" action="/authorize">
<input type="hidden" name="handle" value="%s">
<div class="actions">
<button class="primary" type="submit" name="decision" value="approve">Authorize</button>
<button type="submit" name="decision" value="deny">Cancel</button>
</div>
</form></main></body></html>`,
		html.EscapeString(p.resourceName),
		consentStyle,
		html.EscapeString(client.Name),
		html.EscapeString(p.resourceName),
		html.EscapeString(userEmail),
		html.EscapeString(p.resourceName),
		html.EscapeString(redirectHost),
		warning,
		html.EscapeString(handle),
	)

	formAction := "'self'"
	if src := formActionSource(redirectURI); src != "" {
		formAction += " " + src
	}
	csp := strings.Join([]string{
		"default-src 'self'",
		"frame-ancestors 'none'",
		"base-uri 'none'",
		"object-src 'none'",
		"style-src " + consentStyleHash,
		"form-action " + formAction,
	}, "; ")

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, page)
}

func (p *Provider) handleAuthorizePost(w http.ResponseWriter, r *http.Request) {
	userEmail, err := p.access.Authenticate(r)
	if err != nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form body", http.StatusBadRequest)
		return
	}
	handleStr := r.FormValue("handle")
	decision := r.FormValue("decision")
	if handleStr == "" || (decision != "approve" && decision != "deny") {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	cookie, err := r.Cookie(consentCookieName)
	if err != nil || cookie.Value == "" {
		http.Error(w, "authorization request expired or invalid; please restart from your client", http.StatusBadRequest)
		return
	}

	var handle consentHandlePayload
	if err := p.sealer.unseal(prefixConsent, purposeConsent, handleStr, &handle); err != nil {
		http.Error(w, "authorization request expired or invalid; please restart from your client", http.StatusBadRequest)
		return
	}
	if handle.Exp <= p.now().Unix() ||
		subtle.ConstantTimeCompare([]byte(handle.Nonce), []byte(cookie.Value)) != 1 ||
		handle.UserEmail != userEmail {
		http.Error(w, "authorization request expired or invalid; please restart from your client", http.StatusBadRequest)
		return
	}

	// Clear the one-time CSRF cookie.
	http.SetCookie(w, &http.Cookie{
		Name:     consentCookieName,
		Value:    "",
		Path:     "/authorize",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   p.secureCookie,
		SameSite: http.SameSiteLaxMode,
	})

	if decision == "deny" {
		target := appendQuery(handle.RedirectURI, map[string]string{
			"error": "access_denied",
			"state": handle.State,
		})
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	jti, err := randomToken(12)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	code, err := p.sealer.seal(prefixAuthCode, purposeAuthCode, authCodePayload{
		ClientID:      handle.ClientID,
		RedirectURI:   handle.RedirectURI,
		CodeChallenge: handle.CodeChallenge,
		Sub:           userEmail,
		Scope:         handle.Scope,
		Resource:      handle.Resource,
		JTI:           jti,
		Exp:           p.now().Add(authCodeTTL).Unix(),
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	target := appendQuery(handle.RedirectURI, map[string]string{
		"code":  code,
		"state": handle.State,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

// --- Token endpoint (/token) ---

type accessTokenPayload struct {
	Iss      string `json:"iss"`
	Aud      string `json:"aud"`
	Sub      string `json:"sub"`
	ClientID string `json:"cid"`
	Scope    string `json:"sc,omitempty"`
	Iat      int64  `json:"iat"`
	Exp      int64  `json:"exp"`
}

type refreshTokenPayload struct {
	Iss      string `json:"iss"`
	Sub      string `json:"sub"`
	ClientID string `json:"cid"`
	Scope    string `json:"sc,omitempty"`
	Iat      int64  `json:"iat"`
	Exp      int64  `json:"exp"`
}

func (p *Provider) handleToken(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}

	clientID, clientSecret := extractClientCredentials(r)

	switch r.FormValue("grant_type") {
	case "authorization_code":
		p.handleAuthCodeGrant(w, r, clientID, clientSecret)
	case "refresh_token":
		p.handleRefreshGrant(w, r, clientID, clientSecret)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "supported grant_types: authorization_code, refresh_token")
	}
}

func (p *Provider) handleAuthCodeGrant(w http.ResponseWriter, r *http.Request, clientID, clientSecret string) {
	codeStr := r.FormValue("code")
	redirectURI := r.FormValue("redirect_uri")
	codeVerifier := r.FormValue("code_verifier")
	resource := r.FormValue("resource")

	var code authCodePayload
	if err := p.sealer.unseal(prefixAuthCode, purposeAuthCode, codeStr, &code); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid authorization code")
		return
	}
	if code.Exp <= p.now().Unix() {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code expired")
		return
	}
	if clientID == "" || clientID != code.ClientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}
	if err := p.authenticateClient(clientID, clientSecret); err != nil {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", err.Error())
		return
	}
	if redirectURI != code.RedirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
		return
	}
	if !verifyPKCE(codeVerifier, code.CodeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	}
	if resource != "" && !p.isAllowedResource(resource) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target", "invalid resource")
		return
	}
	if !p.markCodeUsed(code.JTI, code.Exp) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code already used")
		return
	}

	p.issueTokens(w, code.Sub, code.ClientID, code.Scope)
}

func (p *Provider) handleRefreshGrant(w http.ResponseWriter, r *http.Request, clientID, clientSecret string) {
	rtStr := r.FormValue("refresh_token")
	var rt refreshTokenPayload
	if err := p.sealer.unseal(prefixRefreshToken, purposeRefreshToken, rtStr, &rt); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid refresh token")
		return
	}
	if rt.Iss != p.origin || rt.Exp <= p.now().Unix() {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token expired")
		return
	}
	if clientID != "" && clientID != rt.ClientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}
	if err := p.authenticateClient(rt.ClientID, clientSecret); err != nil {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", err.Error())
		return
	}

	p.issueTokens(w, rt.Sub, rt.ClientID, rt.Scope)
}

func (p *Provider) authenticateClient(clientID, clientSecret string) error {
	var client clientPayload
	if err := p.sealer.unseal(prefixClient, purposeClient, clientID, &client); err != nil {
		return errors.New("unknown client_id")
	}
	if client.AuthMethod != "none" {
		if !p.sealer.verifyClientSecret(clientID, clientSecret) {
			return errors.New("invalid client_secret")
		}
	}
	return nil
}

func (p *Provider) issueTokens(w http.ResponseWriter, sub, clientID, scope string) {
	now := p.now()
	accessToken, err := p.sealer.seal(prefixAccessToken, purposeAccessToken, accessTokenPayload{
		Iss:      p.origin,
		Aud:      p.resourceURL,
		Sub:      sub,
		ClientID: clientID,
		Scope:    scope,
		Iat:      now.Unix(),
		Exp:      now.Add(p.accessTokenTTL).Unix(),
	})
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue access token")
		return
	}
	refreshToken, err := p.sealer.seal(prefixRefreshToken, purposeRefreshToken, refreshTokenPayload{
		Iss:      p.origin,
		Sub:      sub,
		ClientID: clientID,
		Scope:    scope,
		Iat:      now.Unix(),
		Exp:      now.Add(p.refreshTokenTTL).Unix(),
	})
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue refresh token")
		return
	}

	resp := map[string]any{
		"access_token":  accessToken,
		"token_type":    "Bearer",
		"expires_in":    int(p.accessTokenTTL.Seconds()),
		"refresh_token": refreshToken,
	}
	if scope != "" {
		resp["scope"] = scope
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, resp)
}

func (p *Provider) markCodeUsed(jti string, exp int64) bool {
	now := p.now().Unix()
	p.usedMu.Lock()
	defer p.usedMu.Unlock()
	// Prune expired entries lazily.
	for k, v := range p.usedCodes {
		if v <= now {
			delete(p.usedCodes, k)
		}
	}
	if _, exists := p.usedCodes[jti]; exists {
		return false
	}
	p.usedCodes[jti] = exp
	return true
}

// --- Helpers ---

func (p *Provider) isAllowedResource(resource string) bool {
	norm := strings.TrimSuffix(strings.TrimSpace(resource), "/")
	return norm == p.resourceURL || norm == p.origin
}

func extractBearerToken(header string) (string, bool) {
	if header == "" {
		return "", false
	}
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	return strings.TrimSpace(parts[1]), true
}

func extractClientCredentials(r *http.Request) (string, string) {
	if id, secret, ok := r.BasicAuth(); ok {
		return id, secret
	}
	return r.FormValue("client_id"), r.FormValue("client_secret")
}

func isValidRedirectURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Fragment != "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		return u.Host != ""
	case "http":
		return isLoopbackHost(u.Hostname())
	case "javascript", "data", "vbscript", "file", "blob":
		return false
	default:
		// Custom URI schemes for native apps (e.g. cursor://, vscode://, claude://).
		return true
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func matchesRegisteredRedirect(candidate string, registered []string) bool {
	if candidate == "" {
		return false
	}
	for _, reg := range registered {
		if candidate == reg {
			return true
		}
		// RFC 8252 §7.3: allow dynamic loopback ports when scheme, loopback host, and path match.
		cu, err1 := url.Parse(candidate)
		ru, err2 := url.Parse(reg)
		if err1 == nil && err2 == nil &&
			strings.EqualFold(cu.Scheme, "http") && strings.EqualFold(ru.Scheme, "http") &&
			isLoopbackHost(cu.Hostname()) && strings.EqualFold(cu.Hostname(), ru.Hostname()) &&
			cu.Path == ru.Path && cu.RawQuery == ru.RawQuery && cu.Fragment == "" {
			return true
		}
	}
	return false
}

func describeRedirect(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return raw, false
	}
	if u.Scheme == "http" || u.Scheme == "https" {
		return u.Host, isLoopbackHost(u.Hostname())
	}
	return u.Scheme + "://" + u.Host, false
}

func formActionSource(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return ""
	}
	if u.Scheme == "http" || u.Scheme == "https" {
		return u.Scheme + "://" + u.Host
	}
	return u.Scheme + ":"
}

func appendQuery(base string, params map[string]string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func setCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, MCP-Protocol-Version, Mcp-Session-Id")
	w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	log.Printf("mcpauth: oauth error %d %s: %s", status, code, desc)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}
