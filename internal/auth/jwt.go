package auth

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const keyID = "gw-1"

// Signer owns the RSA key used for id_tokens and the HMAC key used for state.
// The RSA key is persisted so a gateway restart does not invalidate tokens
// WeKnora may still be validating.
type Signer struct {
	key   *rsa.PrivateKey
	state []byte
}

func NewSigner(dataDir string) (*Signer, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}

	keyPath := filepath.Join(dataDir, "id_rsa.pem")
	key, err := loadOrCreateRSAKey(keyPath)
	if err != nil {
		return nil, err
	}

	statePath := filepath.Join(dataDir, "state.key")
	secret, err := os.ReadFile(statePath)
	if err != nil || len(secret) < 32 {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
		if err := os.WriteFile(statePath, secret, 0o600); err != nil {
			return nil, err
		}
	}

	return &Signer{key: key, state: secret}, nil
}

func loadOrCreateRSAKey(path string) (*rsa.PrivateKey, error) {
	if raw, err := os.ReadFile(path); err == nil {
		if block, _ := pem.Decode(raw); block != nil {
			if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
				return key, nil
			}
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

// SignIDToken produces an RS256 JWT carrying exactly the claims WeKnora reads:
// sub, email, name. exp/iss/aud are mandatory for its verifier.
func (s *Signer) SignIDToken(issuer, audience, sub, email, name string) (string, error) {
	now := time.Now()
	header := map[string]any{"alg": "RS256", "typ": "JWT", "kid": keyID}
	claims := map[string]any{
		"iss":                issuer,
		"aud":                audience,
		"sub":                sub,
		"email":              email,
		"email_verified":     true,
		"name":               name,
		"preferred_username": name,
		"iat":                now.Unix(),
		"exp":                now.Add(5 * time.Minute).Unix(),
	}

	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}

	signingInput := b64(headerJSON) + "." + b64(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + b64(sig), nil
}

// JWKS renders the public half of the signing key.
func (s *Signer) JWKS() ([]byte, error) {
	pub := s.key.PublicKey
	return json.Marshal(map[string]any{
		"keys": []map[string]any{{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": keyID,
			"n":   b64(pub.N.Bytes()),
			"e":   b64(big.NewInt(int64(pub.E)).Bytes()),
		}},
	})
}

// StatePayload is what we carry through DingTalk. WeKnora's own signed state
// rides inside it untouched so its callback validation keeps working.
type StatePayload struct {
	OriginState string `json:"s"`
	RedirectURI string `json:"r"`
	ClientID    string `json:"c"`
	IssuedAt    int64  `json:"t"`
}

func (s *Signer) SignState(p StatePayload) string {
	if p.IssuedAt == 0 {
		p.IssuedAt = time.Now().Unix()
	}
	raw, _ := json.Marshal(p)
	body := b64(raw)
	return body + "." + b64(s.mac(body))
}

func (s *Signer) VerifyState(value string) (*StatePayload, error) {
	parts := strings.Split(value, ".")
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed state")
	}
	if !hmac.Equal([]byte(parts[1]), []byte(b64(s.mac(parts[0])))) {
		return nil, fmt.Errorf("state signature mismatch")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("state decode failed: %w", err)
	}
	var p StatePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("state parse failed: %w", err)
	}
	if time.Since(time.Unix(p.IssuedAt, 0)) > 15*time.Minute {
		return nil, fmt.Errorf("state expired")
	}
	return &p, nil
}

func (s *Signer) mac(body string) []byte {
	h := hmac.New(sha256.New, s.state)
	h.Write([]byte(body))
	return h.Sum(nil)
}

// MAC signs an arbitrary payload with the state HMAC key. Exposed for
// callers that build their own signed tokens on top of the gateway key
// (e.g. the one-tap approval links in the review flow).
func (s *Signer) MAC(body string) []byte {
	return s.mac(body)
}

func b64(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}
