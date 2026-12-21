package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
)

const dingTalkAuthorizeURL = "https://login.dingtalk.com/oauth2/auth"

// Gateway holds everything the HTTP handlers need.
type Gateway struct {
	cfg    *Config
	store  *Store
	signer *Signer
	dt     *DingTalk

	// creds records observed WeKnora refresh tokens so replays can survive
	// the 24h access-token expiry. Assigned in main.go; nil when disabled.
	creds *CredStore

	// review holds KB ingestion requests until a space owner approves them.
	// Assigned in main.go; nil in tests that don't exercise review.
	review *ReviewStore
}

func NewGateway(cfg *Config, store *Store, signer *Signer) *Gateway {
	g := &Gateway{cfg: cfg, store: store, signer: signer}
	if cfg.MockUser == "" {
		g.dt = NewDingTalk(cfg)
	}
	return g
}

func (g *Gateway) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/.well-known/openid-configuration", g.handleDiscovery)
	// Some clients build the discovery URL from a path-prefixed issuer. Serve
	// both shapes so either configuration works.
	mux.HandleFunc("/sso/.well-known/openid-configuration", g.handleDiscovery)
	mux.HandleFunc("/sso/authorize", g.handleAuthorize)
	mux.HandleFunc("/sso/callback", g.handleCallback)
	mux.HandleFunc("/sso/token", g.handleToken)
	mux.HandleFunc("/sso/userinfo", g.handleUserInfo)
	mux.HandleFunc("/sso/jwks.json", g.handleJWKS)
	mux.HandleFunc("/sso/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})

	// Reviewer console. The page itself is public so a reviewer without a
	// gateway cookie can still load it; every API below requires a session —
	// either the cookie issued at /sso/callback, or a WeKnora Bearer token
	// that gets verified upstream and exchanged for a cookie on the spot.
	mux.HandleFunc("GET /sso/review", g.handleReviewPage)
	mux.HandleFunc("GET /sso/review/api/items", g.withSession(g.handleReviewItems))
	mux.HandleFunc("GET /sso/review/api/items/{id}/file", g.withSession(g.handleReviewItemAction))
	mux.HandleFunc("POST /sso/review/api/items/{id}/approve", g.withSession(g.handleReviewItemAction))
	mux.HandleFunc("POST /sso/review/api/items/{id}/reject", g.withSession(g.handleReviewItemAction))

	// One-tap approval page for DingTalk cards. Token-gated (HMAC link),
	// deliberately outside the session guard.
	mux.HandleFunc("GET /sso/approve", g.handleApprovePage)
	mux.HandleFunc("POST /sso/approve/confirm", g.handleApproveConfirm)
	mux.HandleFunc("GET /sso/approve/file", g.handleApproveFile)

	mux.HandleFunc("/", g.handleProxy)
	return withLogging(mux)
}

func (g *Gateway) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                g.cfg.PublicBaseURL,
		"authorization_endpoint":                g.cfg.PublicBaseURL + "/sso/authorize",
		"token_endpoint":                        g.cfg.InternalBaseURL + "/sso/token",
		"userinfo_endpoint":                     g.cfg.InternalBaseURL + "/sso/userinfo",
		"jwks_uri":                              g.cfg.InternalBaseURL + "/sso/jwks.json",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"scopes_supported":                      []string{"openid", "profile", "email"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_post"},
		"claims_supported":                      []string{"sub", "email", "email_verified", "name", "preferred_username"},
	})
}

// handleAuthorize receives WeKnora's authorization request, validates it, then
// wraps the original signed state and redirects to DingTalk.
func (g *Gateway) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	if q.Get("client_id") != g.cfg.ClientID {
		http.Error(w, "unknown client_id", http.StatusBadRequest)
		return
	}
	if rt := q.Get("response_type"); rt != "" && rt != "code" {
		http.Error(w, "only response_type=code is supported", http.StatusBadRequest)
		return
	}
	redirectURI := q.Get("redirect_uri")
	if !g.redirectAllowed(redirectURI) {
		http.Error(w, "redirect_uri not allowed", http.StatusBadRequest)
		return
	}

	state := g.signer.SignState(StatePayload{
		OriginState: q.Get("state"),
		RedirectURI: redirectURI,
		ClientID:    q.Get("client_id"),
	})

	params := url.Values{}
	params.Set("client_id", g.cfg.DingTalkAppKey)
	params.Set("redirect_uri", g.callbackFor(r))
	params.Set("response_type", "code")
	params.Set("scope", "openid")
	params.Set("state", state)
	params.Set("prompt", "consent")

	http.Redirect(w, r, dingTalkAuthorizeURL+"?"+params.Encode(), http.StatusFound)
}

// callbackFor builds the DingTalk redirect_uri from the request origin so the
// browser stays on the address it opened WeKnora with (127.0.0.1:8080,
// localhost:8088, ...). WeKnora's login page now sends the authorize request
// same-origin, so the Host header is exactly the origin the user browses.
//
// The host must be in AllowedRedirectHosts — the same list that guards the
// WeKnora-side redirect_uri — otherwise a crafted Host header could aim the
// DingTalk code at an attacker's machine; anything else falls back to
// PUBLIC_BASE_URL (the fixed registered address).
func (g *Gateway) callbackFor(r *http.Request) string {
	scheme := "http"
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = p
	} else if r.TLS != nil {
		scheme = "https"
	}
	if u, err := url.Parse(scheme + "://" + r.Host + "/sso/callback"); err == nil && g.hostAllowed(u.Hostname()) {
		return u.String()
	}
	return g.cfg.PublicBaseURL + "/sso/callback"
}

// hostAllowed reports whether hostname is covered by AllowedRedirectHosts
// ("*.example.com" permits subdomains).
func (g *Gateway) hostAllowed(host string) bool {
	host = strings.ToLower(host)
	for _, allowed := range g.cfg.AllowedRedirectHosts {
		if strings.HasPrefix(allowed, "*.") {
			if strings.HasSuffix(host, allowed[1:]) || host == allowed[2:] {
				return true
			}
			continue
		}
		if host == allowed {
			return true
		}
	}
	return false
}

// handleCallback finishes the DingTalk leg and hands a single-use code back to
// WeKnora's own OIDC callback, which is what actually creates the user and
// issues the JWT.
func (g *Gateway) handleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	state, err := g.signer.VerifyState(q.Get("state"))
	if err != nil {
		log.Printf("callback rejected: %v", err)
		http.Error(w, "invalid state", http.StatusBadRequest)
		return
	}

	if errParam := q.Get("error"); errParam != "" {
		log.Printf("dingtalk returned error=%s desc=%s", errParam, q.Get("error_description"))
		g.redirectWithError(w, r, state, errParam)
		return
	}

	code := q.Get("code")
	if code == "" {
		g.redirectWithError(w, r, state, "missing_code")
		return
	}

	profile, err := g.resolveProfile(r, code)
	if err != nil {
		log.Printf("profile resolution failed: %v", err)
		g.redirectWithError(w, r, state, "profile_failed")
		return
	}

	email := g.store.BindIdentity(profile.UnionID, g.resolveEmail(profile))
	name := profile.Name
	if name == "" {
		name = email
	}

	issued, err := g.store.IssueCode(&Grant{
		Sub:         profile.UnionID,
		Email:       email,
		Name:        name,
		ClientID:    state.ClientID,
		RedirectURI: state.RedirectURI,
	})
	if err != nil {
		log.Printf("failed to issue code: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	log.Printf("login ok unionId=%s userId=%s email=%s", profile.UnionID, profile.UserID, email)

	// Issue the gateway session alongside the OIDC code: the review console
	// at /sso/review needs to know who the browser is, independent of the
	// WeKnora JWT the SPA stores.
	if err := g.setSessionCookie(w, SessionClaims{
		UnionID: profile.UnionID,
		Email:   email,
		Name:    name,
	}); err != nil {
		log.Printf("failed to issue session cookie: %v", err)
	}

	target, err := url.Parse(state.RedirectURI)
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	params := target.Query()
	params.Set("code", issued)
	if state.OriginState != "" {
		params.Set("state", state.OriginState)
	}
	target.RawQuery = params.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func (g *Gateway) resolveProfile(r *http.Request, code string) (*Profile, error) {
	if g.cfg.MockUser != "" {
		parts := strings.Split(g.cfg.MockUser, "|")
		return &Profile{UnionID: parts[0], Email: parts[1], Name: parts[2], UserID: "mock-user"}, nil
	}

	accessToken, err := g.dt.ExchangeCode(r.Context(), code)
	if err != nil {
		return nil, err
	}
	profile, err := g.dt.FetchMe(r.Context(), accessToken)
	if err != nil {
		return nil, err
	}

	if g.cfg.SyncProfile {
		if err := g.dt.Enrich(r.Context(), profile); err != nil {
			// Contact permission is optional. Losing it degrades the email to a
			// synthetic one but must never block sign-in.
			log.Printf("contact enrichment skipped for %s: %v", profile.UnionID, err)
		}
	}
	return profile, nil
}

// resolveEmail picks the account key WeKnora stores in users.email.
//
// WeKnora treats email as the natural key for an OIDC user: the moment this
// value changes, the same person lands on a brand new account with an empty
// workspace. That makes the fallback order matter.
//
// "profile" (the default here) prefers the real corporate mailbox, because
// users expect to see their own address and to be greeted by their real name
// derived from it. If DingTalk does not hand us a mailbox we fall back to the
// unionId, NOT the phone number: people change numbers far more often than
// they change employers, and a shifted number would silently fork the account.
//
// "union" ignores the profile entirely and always keys on unionId. Use it when
// the mailbox itself is known to be unstable (domain migrations, contractors).
func (g *Gateway) resolveEmail(p *Profile) string {
	if !strings.EqualFold(g.cfg.EmailStrategy, "union") {
		if v := strings.TrimSpace(p.Email); v != "" {
			return strings.ToLower(v)
		}
	}
	return "dt_" + sanitizeIdent(p.UnionID) + "@dingtalk.local"
}

func (g *Gateway) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, "invalid_request", "cannot parse form")
		return
	}
	if r.Form.Get("client_secret") != g.cfg.ClientSecret {
		log.Printf("token rejected: bad client_secret")
		writeOAuthError(w, "invalid_client", "client authentication failed")
		return
	}
	if gt := r.Form.Get("grant_type"); gt != "" && gt != "authorization_code" {
		writeOAuthError(w, "unsupported_grant_type", gt)
		return
	}

	grant := g.store.ConsumeCode(r.Form.Get("code"))
	if grant == nil {
		writeOAuthError(w, "invalid_grant", "code is unknown, expired or already used")
		return
	}
	if ru := r.Form.Get("redirect_uri"); ru != "" && ru != grant.RedirectURI {
		writeOAuthError(w, "invalid_grant", "redirect_uri mismatch")
		return
	}

	accessToken, err := g.store.IssueToken(grant)
	if err != nil {
		writeOAuthError(w, "server_error", "cannot issue token")
		return
	}
	idToken, err := g.signer.SignIDToken(g.cfg.PublicBaseURL, grant.ClientID, grant.Sub, grant.Email, grant.Name)
	if err != nil {
		writeOAuthError(w, "server_error", "cannot sign id_token")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": accessToken,
		"id_token":     idToken,
		"token_type":   "Bearer",
		"expires_in":   int(tokenTTL.Seconds()),
	})
}

func (g *Gateway) handleUserInfo(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		w.Header().Set("WWW-Authenticate", `Bearer realm="sso"`)
		writeOAuthError(w, "invalid_token", "bearer token required")
		return
	}
	grant := g.store.LookupToken(strings.TrimSpace(auth[7:]))
	if grant == nil {
		writeOAuthError(w, "invalid_token", "token is unknown or expired")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"sub":                grant.Sub,
		"email":              grant.Email,
		"email_verified":     true,
		"name":               grant.Name,
		"preferred_username": grant.Name,
	})
}

func (g *Gateway) handleJWKS(w http.ResponseWriter, r *http.Request) {
	raw, err := g.signer.JWKS()
	if err != nil {
		http.Error(w, "cannot render jwks", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func (g *Gateway) redirectWithError(w http.ResponseWriter, r *http.Request, state *StatePayload, code string) {
	target, err := url.Parse(state.RedirectURI)
	if err != nil {
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	}
	params := target.Query()
	params.Set("error", code)
	if state.OriginState != "" {
		params.Set("state", state.OriginState)
	}
	target.RawQuery = params.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// redirectAllowed decides whether the redirect_uri WeKnora handed us may be
// used. WeKnora derives its own callback from the URL the browser is on, and
// after login the browser lands back on the native frontend (port 80), not on
// the gateway (:8081). So the check compares hosts only and ignores the port —
// anything on the same host is our own WeKnora instance.
// ALLOWED_REDIRECT_HOSTS, when set, replaces the host with an explicit list;
// a "*." prefix permits subdomains.
func (g *Gateway) redirectAllowed(raw string) bool {
	if raw == "" {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}

	host := strings.ToLower(parsed.Hostname())
	return g.hostAllowed(host)
}

func sanitizeIdent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "unknown"
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeOAuthError(w http.ResponseWriter, code, description string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{
		"error":             code,
		"error_description": description,
	})
}

func withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/sso/") || strings.HasPrefix(r.URL.Path, "/.well-known/") {
			log.Printf("%s %s", r.Method, r.URL.Path)
		}
		next.ServeHTTP(w, r)
	})
}

func (g *Gateway) String() string {
	return fmt.Sprintf("gateway(public=%s internal=%s upstream=%s)", g.cfg.PublicBaseURL, g.cfg.InternalBaseURL, g.cfg.Upstream)
}
