package server

import (
	"fmt"
	"net/http"

	"weknora-sso-gateway/internal/auth"
	"weknora-sso-gateway/internal/config"
	"weknora-sso-gateway/internal/creds"
	"weknora-sso-gateway/internal/dingtalk"
	"weknora-sso-gateway/internal/reviewstore"
)

// Gateway holds everything the HTTP handlers need.
type Gateway struct {
	cfg    *config.Config
	store  *auth.Store
	signer *auth.Signer
	dt     *dingtalk.DingTalk

	// creds records observed WeKnora refresh tokens so replays can survive
	// the 24h access-token expiry. Assigned in main.go; nil when disabled.
	creds *creds.CredStore

	// review holds KB ingestion requests until a space owner approves them.
	// Assigned in main.go; nil in tests that don't exercise review.
	review *reviewstore.ReviewStore
}

func NewGateway(cfg *config.Config, store *auth.Store, signer *auth.Signer) *Gateway {
	g := &Gateway{cfg: cfg, store: store, signer: signer}
	if cfg.MockUser == "" {
		g.dt = dingtalk.NewDingTalk(cfg)
	}
	return g
}

func (g *Gateway) Routes() http.Handler {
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

// String renders a compact identity for logs and debugging.
func (g *Gateway) String() string {
	return fmt.Sprintf("gateway(public=%s internal=%s upstream=%s)", g.cfg.PublicBaseURL, g.cfg.InternalBaseURL, g.cfg.Upstream)
}

// WithReviewStore enables the upload-review flow. Call before Routes().
func (g *Gateway) WithReviewStore(rs *reviewstore.ReviewStore) *Gateway {
	g.review = rs
	return g
}

// WithCredStore enables passive capture of upstream refresh tokens so late
// approvals can replay with fresh credentials. Call before Routes().
func (g *Gateway) WithCredStore(cs *creds.CredStore) *Gateway {
	g.creds = cs
	return g
}
