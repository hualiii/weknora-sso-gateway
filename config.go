package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds every knob the gateway needs. Everything is environment driven
// so the binary can be deployed without a config file.
type Config struct {
	// ListenAddr is the address the gateway binds to. This is the only port
	// users ever touch.
	ListenAddr string

	// Upstream is the WeKnora backend the gateway proxies to. It should bind
	// to loopback so it cannot be reached directly.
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

	// AllowedRedirectPrefix guards the redirect_uri handed to us by the
	// WeKnora frontend. Anything outside it is rejected.
	AllowedRedirectPrefix string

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
}

func loadConfig() (*Config, error) {
	cfg := &Config{
		ListenAddr:            env("GATEWAY_ADDR", ":8080"),
		Upstream:              strings.TrimRight(env("UPSTREAM", "http://127.0.0.1:8081"), "/"),
		PublicBaseURL:         strings.TrimRight(env("PUBLIC_BASE_URL", "http://localhost:8080"), "/"),
		InternalBaseURL:       strings.TrimRight(env("INTERNAL_BASE_URL", "http://127.0.0.1:8080"), "/"),
		ClientID:              env("CLIENT_ID", "weknora"),
		ClientSecret:          env("CLIENT_SECRET", ""),
		DingTalkAppKey:        env("DINGTALK_APP_KEY", ""),
		DingTalkAppSecret:     env("DINGTALK_APP_SECRET", ""),
		DingTalkCorpID:        env("DINGTALK_CORP_ID", ""),
		SyncProfile:           envBool("DINGTALK_SYNC_PROFILE", true),
		EmailStrategy:         strings.ToLower(env("DINGTALK_EMAIL_STRATEGY", "union")),
		AllowedRedirectPrefix: env("ALLOWED_REDIRECT_PREFIX", ""),
		HidePasswordForm:      envBool("HIDE_PASSWORD_FORM", true),
		DataDir:               env("DATA_DIR", "./data"),
		MockUser:              env("MOCK_USER", ""),
	}

	if cfg.AllowedRedirectPrefix == "" {
		cfg.AllowedRedirectPrefix = cfg.PublicBaseURL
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
