package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	codeTTL  = 60 * time.Second
	tokenTTL = 5 * time.Minute
)

// Grant is the identity handed from /sso/callback to /sso/token, then from
// /sso/token to /sso/userinfo. It never carries the DingTalk access token:
// once we have resolved who the user is, DingTalk is out of the loop.
type Grant struct {
	Sub         string
	Email       string
	Name        string
	ClientID    string
	RedirectURI string
	ExpiresAt   time.Time
}

// Store keeps short-lived grants in memory and the unionId -> email binding on
// disk. The binding is what makes re-login reuse the same WeKnora account even
// if the user's DingTalk profile changes later.
type Store struct {
	mu           sync.Mutex
	codes        map[string]*Grant
	tokens       map[string]*Grant
	identity     map[string]string
	identityPath string
}

func NewStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		codes:        map[string]*Grant{},
		tokens:       map[string]*Grant{},
		identity:     map[string]string{},
		identityPath: filepath.Join(dataDir, "identities.json"),
	}
	if raw, err := os.ReadFile(s.identityPath); err == nil {
		_ = json.Unmarshal(raw, &s.identity)
	}
	go s.janitor()
	return s, nil
}

func (s *Store) janitor() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		now := time.Now()
		s.mu.Lock()
		for k, g := range s.codes {
			if now.After(g.ExpiresAt) {
				delete(s.codes, k)
			}
		}
		for k, g := range s.tokens {
			if now.After(g.ExpiresAt) {
				delete(s.tokens, k)
			}
		}
		s.mu.Unlock()
	}
}

// IssueCode creates the single-use code WeKnora will exchange at /sso/token.
func (s *Store) IssueCode(g *Grant) (string, error) {
	code, err := randomToken()
	if err != nil {
		return "", err
	}
	g.ExpiresAt = time.Now().Add(codeTTL)
	s.mu.Lock()
	s.codes[code] = g
	s.mu.Unlock()
	return code, nil
}

// ConsumeCode removes the code before returning it, so a replayed code can
// never be exchanged twice.
func (s *Store) ConsumeCode(code string) *Grant {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.codes[code]
	if !ok {
		return nil
	}
	delete(s.codes, code)
	if time.Now().After(g.ExpiresAt) {
		return nil
	}
	return g
}

func (s *Store) IssueToken(g *Grant) (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	copy := *g
	copy.ExpiresAt = time.Now().Add(tokenTTL)
	s.mu.Lock()
	s.tokens[token] = &copy
	s.mu.Unlock()
	return token, nil
}

func (s *Store) LookupToken(token string) *Grant {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.tokens[token]
	if !ok || time.Now().After(g.ExpiresAt) {
		return nil
	}
	return g
}

// BindIdentity records the first email we saw for a unionId and returns the
// authoritative one. First write wins.
func (s *Store) BindIdentity(unionID, candidateEmail string) string {
	if unionID == "" {
		return candidateEmail
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.identity[unionID]; ok && existing != "" {
		return existing
	}
	s.identity[unionID] = candidateEmail
	s.persistLocked()
	return candidateEmail
}

// UnionIDByEmail reverses the binding so a notification can find the
// DingTalk user behind a WeKnora account email. Case-insensitive on purpose:
// WeKnora lowercases emails on issue, member lists may not.
func (s *Store) UnionIDByEmail(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for union, bound := range s.identity {
		if strings.ToLower(bound) == email {
			return union
		}
	}
	return ""
}

func (s *Store) persistLocked() {
	raw, err := json.MarshalIndent(s.identity, "", "  ")
	if err != nil {
		return
	}
	tmp := s.identityPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.identityPath)
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
