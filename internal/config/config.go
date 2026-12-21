package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds every knob the gateway needs. Everything is environment driven
// so the binary can be deployed without a config file.
type Config struct {
	// Env is the environment name this process was started with (local, dev,
	// test, or whatever ENV says). Only used for logging and to pick the
	// default data directory, never for behaviour.
	Env string

	// ListenAddr is the address the gateway binds to. Keep it off WeKnora's
	// own ports (80 / 8080) so the existing deployment never has to move.
	ListenAddr string

	// Upstream is what the gateway proxies to. In the full compose layout
	// this is the frontend nginx (:80), which in turn forwards /api/ to
	// app:8080. Point it at http://app:8080 only if the frontend is absent.
	Upstream string

	// PublicBaseURL is what the browser sees. Used to build the DingTalk
	// redirect_uri and the authorize endpoint advertised in discovery.
	PublicBaseURL string

	// InternalBaseURL is what WeKnora's Go process uses for server-to-server
	// calls (token, userinfo, jwks, discovery). Kept separate from
	// PublicBaseURL so the backend never has to traverse the proxy.
	InternalBaseURL string

	ClientID     string
	ClientSecret string

	DingTalkAppKey    string
	DingTalkAppSecret string
	DingTalkCorpID    string

	// SyncProfile enables the contact-directory lookup that fills in the real
	// name, corporate email and department. Requires Contact.User.Read.
	SyncProfile bool

	// EmailStrategy decides what lands in WeKnora's users.email, which is the
	// natural key for an OIDC account. "union" (default) derives it from the
	// DingTalk unionId so it never drifts; "profile" prefers the real address
	// and falls back to phone then unionId.
	EmailStrategy string

	// AllowedRedirectHosts lists the hosts whose redirect_uri we accept.
	// Ports are ignored on purpose: WeKnora builds its callback from the
	// host the browser is on, and after login the browser sits on the native
	// frontend (:80) rather than the gateway (:8081). Defaults to the host of
	// PublicBaseURL. ALLOWED_REDIRECT_HOSTS overrides it, "*.example.com"
	// allows subdomains.
	AllowedRedirectHosts []string

	// LocalLoginAllowlist holds the emails still permitted to use the
	// password endpoint. Empty means password login stays fully open.
	LocalLoginAllowlist []string

	// HidePasswordForm injects CSS into the proxied login page so only the
	// DingTalk button remains. Purely cosmetic; the API guard is the real
	// enforcement.
	HidePasswordForm bool

	DataDir string

	// MockUser, when set, skips DingTalk entirely and treats every login as
	// this identity. Format: "unionId|email|name". For pipeline testing only.
	MockUser string

	// ReviewEnabled turns on the upload review interception: KB content
	// ingestion calls (file/url/manual/faq/wiki) are held by the gateway and
	// only forwarded to WeKnora after the KB creator approves them on
	// /sso/review. Default true.
	ReviewEnabled bool

	// ReviewAdmins lists emails that can see and decide every pending item,
	// used as the fallback reviewer when the KB creator cannot be resolved
	// from the tenant member list.
	ReviewAdmins []string

	// ReviewMaxBodyMB caps how large an intercepted upload body may get
	// before the gateway refuses to spool it. Default 200.
	ReviewMaxBodyMB int

	// ReviewRetentionDays keeps decided (approved/rejected/expired) items
	// around for audit before the janitor purges them. Default 30.
	ReviewRetentionDays int

	// DingTalkAgentID is the micro-app AgentId used by corpconversation
	// asyncsend_v2. Empty disables every DingTalk push (approval cards,
	// result receipts, reject/expire notices).
	DingTalkAgentID string

	// ReviewTokenTTL is how long a one-tap approval link stays valid. The
	// links ride inside DingTalk approval cards sent to the reviewer.
	// Default 7 days.
	ReviewTokenTTL time.Duration

	// ReviewBotWebhook is an optional custom-robot webhook; when set, every
	// new pending item is broadcast to that group read-only (approvals still
	// happen via the reviewer's card or the web dialog).
	ReviewBotWebhook string

	// ReviewReplayRefresh removes the 24h approval deadline. When true the
	// gateway captures the WeKnora refresh tokens observed in proxied auth
	// traffic (login / OIDC callback / switch-tenant / refresh) and, when a
	// replay hits 401, exchanges the uploader's refresh token for a fresh
	// access token before giving up. Default true.
	ReviewReplayRefresh bool
}

func LoadConfig() (*Config, error) {
	envName := env("ENV", "local")

	cfg := &Config{
		Env:               envName,
		ListenAddr:        env("GATEWAY_ADDR", ":8080"),
		Upstream:          strings.TrimRight(env("UPSTREAM", "http://127.0.0.1:8081"), "/"),
		PublicBaseURL:     strings.TrimRight(env("PUBLIC_BASE_URL", "http://localhost:8080"), "/"),
		InternalBaseURL:   strings.TrimRight(env("INTERNAL_BASE_URL", "http://127.0.0.1:8080"), "/"),
		ClientID:          env("CLIENT_ID", "weknora"),
		ClientSecret:      env("CLIENT_SECRET", ""),
		DingTalkAppKey:    env("DINGTALK_APP_KEY", ""),
		DingTalkAppSecret: env("DINGTALK_APP_SECRET", ""),
		DingTalkCorpID:    env("DINGTALK_CORP_ID", ""),
		SyncProfile:       envBool("DINGTALK_SYNC_PROFILE", true),
		EmailStrategy:     strings.ToLower(env("DINGTALK_EMAIL_STRATEGY", "union")),
		HidePasswordForm:  envBool("HIDE_PASSWORD_FORM", true),
		// Each environment keeps its own data dir, so the signing key and the
		// unionId bindings of one environment can never leak into another.
		DataDir:  env("DATA_DIR", "./data/"+envName),
		MockUser: env("MOCK_USER", ""),

		ReviewEnabled:       envBool("REVIEW_ENABLED", true),
		ReviewMaxBodyMB:     envInt("REVIEW_MAX_BODY_MB", 200),
		ReviewRetentionDays: envInt("REVIEW_RETENTION_DAYS", 30),
		DingTalkAgentID:     env("DINGTALK_AGENT_ID", ""),
		ReviewTokenTTL:      time.Duration(envInt("REVIEW_TOKEN_TTL_DAYS", 7)) * 24 * time.Hour,
		ReviewBotWebhook:    env("REVIEW_BOT_WEBHOOK", ""),
		ReviewReplayRefresh: envBool("REVIEW_REPLAY_REFRESH", true),
	}

	for _, item := range strings.Split(env("REVIEW_ADMINS", ""), ",") {
		if item = strings.ToLower(strings.TrimSpace(item)); item != "" {
			cfg.ReviewAdmins = append(cfg.ReviewAdmins, item)
		}
	}

	if raw := strings.TrimSpace(os.Getenv("ALLOWED_REDIRECT_HOSTS")); raw != "" {
		for _, item := range strings.Split(raw, ",") {
			if item = strings.ToLower(strings.TrimSpace(item)); item != "" {
				cfg.AllowedRedirectHosts = append(cfg.AllowedRedirectHosts, item)
			}
		}
	}
	if len(cfg.AllowedRedirectHosts) == 0 {
		host := strings.ToLower(strings.TrimSpace(cfg.PublicBaseURL))
		if u, err := url.Parse(host); err == nil && u.Hostname() != "" {
			cfg.AllowedRedirectHosts = []string{u.Hostname()}
		}
		if len(cfg.AllowedRedirectHosts) == 0 {
			return nil, fmt.Errorf("cannot derive redirect host from PUBLIC_BASE_URL %q; set ALLOWED_REDIRECT_HOSTS", cfg.PublicBaseURL)
		}
	}

	if cfg.EmailStrategy != "union" && cfg.EmailStrategy != "profile" {
		return nil, fmt.Errorf("DINGTALK_EMAIL_STRATEGY must be \"union\" or \"profile\", got %q", cfg.EmailStrategy)
	}

	for _, item := range strings.Split(env("LOCAL_LOGIN_ALLOWLIST", ""), ",") {
		if item = strings.TrimSpace(item); item != "" {
			cfg.LocalLoginAllowlist = append(cfg.LocalLoginAllowlist, strings.ToLower(item))
		}
	}

	if cfg.ClientSecret == "" {
		return nil, fmt.Errorf("CLIENT_SECRET is required (must match OIDC_AUTH_CLIENT_SECRET in WeKnora)")
	}
	if cfg.MockUser == "" {
		if cfg.DingTalkAppKey == "" || cfg.DingTalkAppSecret == "" {
			return nil, fmt.Errorf("DINGTALK_APP_KEY and DINGTALK_APP_SECRET are required unless MOCK_USER is set")
		}
	}
	if parts := strings.Split(cfg.MockUser, "|"); cfg.MockUser != "" && len(parts) != 3 {
		return nil, fmt.Errorf("MOCK_USER must be \"unionId|email|name\", got %q", cfg.MockUser)
	}

	return cfg, nil
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return parsed
}

func envInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}
