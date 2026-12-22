package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
)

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
	g.creds.Observe(payload.User.Email, payload.Token, payload.RefreshToken)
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
	g.creds.Observe(email, payload.Token, payload.RefreshToken)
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
		email = g.creds.RefreshEmailFor(oldRefresh)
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
	g.creds.Observe(email, payload.AccessToken, payload.RefreshToken)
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

// refreshTokenFor exchanges a user's stored refresh token for a fresh access
// token pair. Used at replay time for any identity on the decision
// credential chain (uploader first, then approver). Returns the
// Authorization header value to use.
func (g *Gateway) refreshTokenFor(email string) (string, bool) {
	if g.creds == nil {
		return "", false
	}
	rt := ""
	if t := g.creds.LookupByEmail(email); t != nil {
		rt = t.Refresh
	}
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
	resp, err := g.creds.Client().Do(req)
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
	g.creds.Observe(email, payload.AccessToken, payload.RefreshToken)
	log.Printf("creds: minted fresh access token for %s", email)
	return "Bearer " + payload.AccessToken, true
}
