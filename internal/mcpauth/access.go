package mcpauth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AccessVerifier authenticates interactive users hitting /authorize.
// When teamDomain and aud are configured, it cryptographically verifies the
// Cloudflare Access JWT (Cf-Access-Jwt-Assertion) against the team's JWKS.
// Otherwise it falls back to Cf-Access-Authenticated-User-Email / X-Forwarded-User.
type AccessVerifier struct {
	teamDomain string
	aud        string
	certsURL   string
	httpClient *http.Client
	now        func() time.Time

	mu        sync.RWMutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

func newAccessVerifier(teamDomain, aud string) *AccessVerifier {
	teamDomain = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(teamDomain), "https://"), "http://")
	teamDomain = strings.TrimSuffix(teamDomain, "/")
	v := &AccessVerifier{
		teamDomain: teamDomain,
		aud:        strings.TrimSpace(aud),
		httpClient: &http.Client{Timeout: 5 * time.Second},
		now:        time.Now,
		keys:       make(map[string]*rsa.PublicKey),
	}
	if teamDomain != "" {
		v.certsURL = "https://" + teamDomain + "/cdn-cgi/access/certs"
	}
	return v
}

// Authenticate returns the authenticated user's normalized email address.
func (v *AccessVerifier) Authenticate(r *http.Request) (string, error) {
	if v.teamDomain != "" && v.aud != "" {
		token := strings.TrimSpace(r.Header.Get("Cf-Access-Jwt-Assertion"))
		if token == "" {
			return "", errors.New("missing Cf-Access-Jwt-Assertion header")
		}
		return v.verifyJWT(r.Context(), token)
	}

	email := strings.TrimSpace(r.Header.Get("Cf-Access-Authenticated-User-Email"))
	if email == "" {
		email = strings.TrimSpace(r.Header.Get("X-Forwarded-User"))
	}
	if email == "" {
		return "", errors.New("missing authenticated user header")
	}
	return strings.ToLower(email), nil
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type jwtClaims struct {
	Iss   string   `json:"iss"`
	Aud   audClaim `json:"aud"`
	Exp   int64    `json:"exp"`
	Nbf   int64    `json:"nbf"`
	Email string   `json:"email"`
}

// audClaim unmarshals JWT "aud" whether encoded as a string or string array.
type audClaim []string

func (a *audClaim) UnmarshalJSON(data []byte) error {
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*a = []string{single}
		return nil
	}
	var multi []string
	if err := json.Unmarshal(data, &multi); err != nil {
		return err
	}
	*a = multi
	return nil
}

func (a audClaim) contains(target string) bool {
	for _, s := range a {
		if s == target {
			return true
		}
	}
	return false
}

func (v *AccessVerifier) verifyJWT(ctx context.Context, token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("malformed JWT")
	}

	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", errors.New("invalid JWT header encoding")
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return "", errors.New("invalid JWT header")
	}
	if hdr.Alg != "RS256" || hdr.Kid == "" {
		return "", errors.New("unsupported JWT algorithm or missing kid")
	}

	pub, err := v.getKey(ctx, hdr.Kid)
	if err != nil {
		return "", err
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("invalid JWT signature encoding")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return "", errors.New("invalid JWT signature")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("invalid JWT payload encoding")
	}
	var claims jwtClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return "", errors.New("invalid JWT claims")
	}

	now := v.now().Unix()
	if claims.Exp <= now {
		return "", errors.New("JWT expired")
	}
	if claims.Nbf > now+60 {
		return "", errors.New("JWT not yet valid")
	}
	expectedIss := "https://" + v.teamDomain
	if claims.Iss != expectedIss {
		return "", fmt.Errorf("unexpected JWT issuer %q", claims.Iss)
	}
	if !claims.Aud.contains(v.aud) {
		return "", errors.New("JWT audience mismatch")
	}
	email := strings.ToLower(strings.TrimSpace(claims.Email))
	if email == "" {
		return "", errors.New("JWT missing email claim")
	}
	return email, nil
}

const jwksCacheTTL = 1 * time.Hour

func (v *AccessVerifier) getKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.RLock()
	key := v.keys[kid]
	fresh := v.now().Sub(v.fetchedAt) < jwksCacheTTL
	v.mu.RUnlock()
	if key != nil && fresh {
		return key, nil
	}

	if err := v.refreshKeys(ctx); err != nil {
		if key != nil {
			// Fall back to cached key if refresh fails temporarily.
			return key, nil
		}
		return nil, err
	}

	v.mu.RLock()
	key = v.keys[kid]
	v.mu.RUnlock()
	if key == nil {
		return nil, fmt.Errorf("unknown JWKS kid %q", kid)
	}
	return key, nil
}

func (v *AccessVerifier) refreshKeys(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.certsURL, nil)
	if err != nil {
		return err
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch JWKS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch JWKS: status %d", resp.StatusCode)
	}

	var doc struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return fmt.Errorf("decode JWKS: %w", err)
	}

	parsed := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.Kid == "" || k.N == "" || k.E == "" {
			continue
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		var e int
		for _, b := range eBytes {
			e = (e << 8) | int(b)
		}
		if e <= 0 {
			continue
		}
		parsed[k.Kid] = &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: e,
		}
	}

	v.mu.Lock()
	v.keys = parsed
	v.fetchedAt = v.now()
	v.mu.Unlock()
	return nil
}
