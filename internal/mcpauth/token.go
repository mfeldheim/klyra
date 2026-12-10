package mcpauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

var (
	errInvalidToken = errors.New("invalid token")
)

// sealer performs authenticated encryption (AES-256-GCM) with domain-separated
// AAD so tokens of one purpose can never be redeemed as another.
type sealer struct {
	key  [32]byte
	aead cipher.AEAD
}

func newSealer(secret string) (*sealer, error) {
	if len(secret) < 16 {
		return nil, errors.New("mcpauth: signing secret must be at least 16 characters")
	}
	key := sha256.Sum256([]byte("klyra-mcp-oauth-v1:" + secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &sealer{key: key, aead: aead}, nil
}

func (s *sealer) seal(prefix, purpose string, payload any) (string, error) {
	plain, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ciphertext := s.aead.Seal(nonce, nonce, plain, []byte(purpose))
	return prefix + base64.RawURLEncoding.EncodeToString(ciphertext), nil
}

func (s *sealer) unseal(prefix, purpose, token string, out any) error {
	if !strings.HasPrefix(token, prefix) {
		return errInvalidToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, prefix))
	if err != nil {
		return errInvalidToken
	}
	nonceSize := s.aead.NonceSize()
	if len(raw) < nonceSize+s.aead.Overhead() {
		return errInvalidToken
	}
	plain, err := s.aead.Open(nil, raw[:nonceSize], raw[nonceSize:], []byte(purpose))
	if err != nil {
		return errInvalidToken
	}
	if err := json.Unmarshal(plain, out); err != nil {
		return errInvalidToken
	}
	return nil
}

// deriveClientSecret statelessly derives a client_secret for confidential
// dynamically registered clients.
func (s *sealer) deriveClientSecret(clientID string) string {
	mac := hmac.New(sha256.New, s.key[:])
	mac.Write([]byte("client-secret:"))
	mac.Write([]byte(clientID))
	return "klyra_cs_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *sealer) verifyClientSecret(clientID, secret string) bool {
	expected := s.deriveClientSecret(clientID)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(secret)) == 1
}

func randomToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("rand: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// verifyPKCE verifies an S256 PKCE code_verifier against code_challenge.
func verifyPKCE(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 || challenge == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}
