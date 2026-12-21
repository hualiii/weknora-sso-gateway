package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// credTokens is the freshest WeKnora token pair observed for one user.
type credTokens struct {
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
	byEmail   map[string]*credTokens
	byRefresh map[string]string
}

func NewCredStore(dataDir, upstream string) (*CredStore, error) {
	s := &CredStore{
		path:      filepath.Join(dataDir, "tokens.json"),
		upstream:  upstream,
		client:    &http.Client{Timeout: 30 * time.Second},
		byEmail:   map[string]*credTokens{},
		byRefresh: map[string]string{},
	}
	raw, err := os.ReadFile(s.path)
	if err == nil {
		var saved map[string]*credTokens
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

// observe records the latest token pair for a user. Empty fields never
// overwrite a stored value.
func (s *CredStore) observe(email, access, refresh string) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.byEmail[email]
	if t == nil {
		t = &credTokens{}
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

// refreshEmailFor attributes a refresh-token request/response to a user by
// matching the (old) refresh token against captured pairs.
func (s *CredStore) refreshEmailFor(oldRefresh string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byRefresh[oldRefresh]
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

// ---- capture ----

// refreshStashKey carries the old refresh token from the request body to the
// response handler through the reverse proxy's request context.
type refreshStashKey struct{}

// stashRefreshRequestBody buffers a small /auth/refresh request body so the
// proxy round trip still has it, and stashes the parsed refresh token in the
// request context for captureAuthResponse.
func stashRefreshRequestBody(r *http.Request) *http.Request {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	_ = r.Body.Close()
	if err != nil {
		r.Body = http.NoBody
		return r
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var payload struct {
		RefreshToken string `json:"refreshToken"`
	}
	if json.Unmarshal(body, &payload) == nil && payload.RefreshToken != "" {
		r = r.WithContext(context.WithValue(r.Context(), refreshStashKey{}, payload.RefreshToken))
	}
	return r
}

// captureAuthResponse inspects one proxied auth response and records any
// token pair it carries. Best effort — capture failures are logged and never
// alter the proxied response.
func (g *Gateway) captureAuthResponse(resp *http.Response) {
	if g.creds == nil || resp.Request == nil {
		return
	}
	path := resp.Request.URL.Path
	switch {
	case path == "/api/v1/auth/oidc/callback" && resp.StatusCode == http.StatusFound:
		g.captureOIDCFragment(resp.Header.Get("Location"))
	case path == "/api/v1/auth/refresh" && resp.StatusCode == http.StatusOK:
		g.captureRefreshResponse(resp)
	case (path == "/api/v1/auth/login" || path == "/api/v1/auth/switch-tenant") && resp.StatusCode == http.StatusOK:
		g.captureTokenBody(resp, "")
	}
}

// captureOIDCFragment decodes the #oidc_result= fragment of WeKnora's OIDC
// redirect: url.QueryEscape(base64url(JSON)) carrying user + token pair.
func (g *Gateway) captureOIDCFragment(location string) {
	const marker = "#oidc_result="
	idx := strings.Index(location, marker)
	if idx < 0 {
		return
	}
	raw, err := url.QueryUnescape(location[idx+len(marker):])
	if err != nil {
		return
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return
	}
	var payload struct {
		Success bool `json:"success"`
		User    struct {
			Email string `json:"email"`
		} `json:"user"`
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
	}
	if json.Unmarshal(decoded, &payload) != nil || !payload.Success || payload.User.Email == "" {
		return
	}
	g.creds.observe(payload.User.Email, payload.Token, payload.RefreshToken)
	log.Printf("creds: captured tokens for %s (oidc callback)", payload.User.Email)
}

// captureTokenBody reads a JSON auth response (login / switch-tenant) that
// carries the token pair flat on the top level.
func (g *Gateway) captureTokenBody(resp *http.Response, fallbackEmail string) {
	raw, ok := drainBody(resp)
	if !ok {
		return
	}
	var payload struct {
		Success bool `json:"success"`
		User    struct {
			Email string `json:"email"`
		} `json:"user"`
		Token        string `json:"token"`
		RefreshToken string `json:"refresh_token"`
	}
	if json.Unmarshal(raw, &payload) != nil || !payload.Success {
		return
	}
	email := firstNonEmpty(payload.User.Email, fallbackEmail)
	if email == "" || payload.Token == "" {
		return
	}
	g.creds.observe(email, payload.Token, payload.RefreshToken)
	log.Printf("creds: captured tokens for %s (%s)", email, resp.Request.URL.Path)
}

// captureRefreshResponse handles POST /auth/refresh responses. They carry the
// rotated pair but no user, so attribution comes from the old refresh token
// stashed out of the request body.
func (g *Gateway) captureRefreshResponse(resp *http.Response) {
	old := resp.Request.Context().Value(refreshStashKey{})
	oldRefresh, _ := old.(string)
	var email string
	if oldRefresh != "" {
		email = g.creds.refreshEmailFor(oldRefresh)
	}
	if email == "" {
		return
	}
	raw, ok := drainBody(resp)
	if !ok {
		return
	}
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.AccessToken == "" {
		return
	}
	g.creds.observe(email, payload.AccessToken, payload.RefreshToken)
	log.Printf("creds: refreshed tokens for %s (auth/refresh)", email)
}

// drainBody reads and replaces a response body so the proxy still serves the
// exact bytes to the browser.
func drainBody(resp *http.Response) ([]byte, bool) {
	if resp.Body == nil {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if err != nil {
		return nil, false
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return raw, true
}

// ---- refresh at replay time ----

// refreshUploaderToken exchanges the uploader's stored refresh token for a
// fresh access token pair. Returns the Authorization header value to use.
func (g *Gateway) refreshUploaderToken(email string) (string, bool) {
	if g.creds == nil {
		return "", false
	}
	g.creds.mu.Lock()
	t := g.creds.byEmail[strings.ToLower(email)]
	rt := ""
	if t != nil {
		rt = t.Refresh
	}
	g.creds.mu.Unlock()
	if rt == "" {
		log.Printf("creds: no refresh token stored for %s", email)
		return "", false
	}

	body, _ := json.Marshal(map[string]string{"refreshToken": rt})
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(g.cfg.Upstream, "/")+"/api/v1/auth/refresh", bytes.NewReader(body))
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.creds.client.Do(req)
	if err != nil {
		log.Printf("creds: refresh call failed for %s: %v", email, err)
		return "", false
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		log.Printf("creds: refresh rejected for %s (status %d) — stored token likely dead", email, resp.StatusCode)
		return "", false
	}
	var payload struct {
		Success      bool   `json:"success"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.AccessToken == "" {
		return "", false
	}
	g.creds.observe(email, payload.AccessToken, payload.RefreshToken)
	log.Printf("creds: minted fresh access token for %s", email)
	return "Bearer " + payload.AccessToken, true
}
