package creds

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// TokenPair is the freshest WeKnora token pair observed for one user.
type TokenPair struct {
	Access    string    `json:"access"`
	Refresh   string    `json:"refresh"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CredStore records the WeKnora tokens the gateway sees in proxied auth
// traffic. WeKnora access tokens expire after 24h, which used to make any
// approval later than that fail as "expired" — the replay hit 401 and the
// item could not be ingested. Capturing refresh tokens removes that deadline:
// at decision time the gateway exchanges the stored refresh token for a fresh
// access token and retries the replay.
//
// Capture points (all responses flow through the reverse proxy):
//   - GET  /api/v1/auth/oidc/callback  — 302 Location carries the token pair
//     inside the #oidc_result= fragment (base64url JSON)
//   - POST /api/v1/auth/login          — JSON body with token + refresh_token
//   - POST /api/v1/auth/switch-tenant  — same shape as login
//   - POST /api/v1/auth/refresh        — JSON body with the rotated pair;
//     attributed to a user via the old refresh token from the request body
//
// Storage is <dataDir>/tokens.json (0600) — the same trust domain as the RSA
// signing key already in that directory. Set REVIEW_REPLAY_REFRESH=false to
// disable both capture and refresh; expired items then behave as before.
type CredStore struct {
	mu        sync.Mutex
	path      string
	upstream  string
	client    *http.Client
	byEmail   map[string]*TokenPair
	byRefresh map[string]string
}

func NewCredStore(dataDir, upstream string) (*CredStore, error) {
	s := &CredStore{
		path:      filepath.Join(dataDir, "tokens.json"),
		upstream:  upstream,
		client:    &http.Client{Timeout: 30 * time.Second},
		byEmail:   map[string]*TokenPair{},
		byRefresh: map[string]string{},
	}
	raw, err := os.ReadFile(s.path)
	if err == nil {
		var saved map[string]*TokenPair
		if json.Unmarshal(raw, &saved) == nil {
			for email, t := range saved {
				if t == nil || t.Refresh == "" {
					continue
				}
				s.byEmail[email] = t
				s.byRefresh[t.Refresh] = email
			}
		}
	}
	return s, nil
}

// Observe records the latest token pair for a user. Empty fields never
// overwrite a stored value.
func (s *CredStore) Observe(email, access, refresh string) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.byEmail[email]
	if t == nil {
		t = &TokenPair{}
		s.byEmail[email] = t
	}
	if access != "" {
		t.Access = access
	}
	if refresh != "" && refresh != t.Refresh {
		if t.Refresh != "" {
			delete(s.byRefresh, t.Refresh)
		}
		t.Refresh = refresh
		s.byRefresh[refresh] = email
	}
	if access != "" || refresh != "" {
		t.UpdatedAt = time.Now()
	}
	s.persistLocked()
}

// RefreshEmailFor attributes a refresh-token request/response to a user by
// matching the (old) refresh token against captured pairs.
func (s *CredStore) RefreshEmailFor(oldRefresh string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byRefresh[oldRefresh]
}

// LookupByEmail returns a copy of the freshest token pair recorded for email,
// or nil when nothing was captured for that user yet.
func (s *CredStore) LookupByEmail(email string) *TokenPair {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.byEmail[strings.ToLower(strings.TrimSpace(email))]
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

// Snapshot returns copies of every captured token pair with an access token,
// freshest first. Used to retry a metadata lookup under another captured
// identity when the original caller's credentials cannot read it (shared
// space uploaders have no membership row in the KB's workspace, so WeKnora
// 403s their tenant member list).
func (s *CredStore) Snapshot() []TokenPair {
	s.mu.Lock()
	defer s.mu.Unlock()
	pairs := make([]TokenPair, 0, len(s.byEmail))
	for _, t := range s.byEmail {
		if t == nil || t.Access == "" {
			continue
		}
		pairs = append(pairs, *t)
	}
	sort.Slice(pairs, func(i, j int) bool {
		return pairs[i].UpdatedAt.After(pairs[j].UpdatedAt)
	})
	return pairs
}

// Client exposes the HTTP client used for upstream refresh calls (30s
// timeout). Callers replay token refreshes through it.
func (s *CredStore) Client() *http.Client {
	return s.client
}

// persistLocked writes the store atomically. Caller holds the mutex.
func (s *CredStore) persistLocked() {
	tmp := s.path + ".tmp"
	raw, err := json.MarshalIndent(s.byEmail, "", "  ")
	if err != nil {
		return
	}
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, s.path)
	}
}
