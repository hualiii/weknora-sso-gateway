package main

import (
	"log"
	"net/http"
	"time"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[sso] ")

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	store, err := NewStore(cfg.DataDir)
	if err != nil {
		log.Fatalf("store: %v", err)
	}

	signer, err := NewSigner(cfg.DataDir)
	if err != nil {
		log.Fatalf("signer: %v", err)
	}

	gw := NewGateway(cfg, store, signer)
	if cfg.ReviewEnabled {
		reviews, err := NewReviewStore(cfg.DataDir, cfg.ReviewMaxBodyMB, cfg.ReviewRetentionDays)
		if err != nil {
			log.Fatalf("review store: %v", err)
		}
		gw.review = reviews
		// Items held before the space-owner upgrade recorded the KB creator
		// as reviewer; re-resolve them against the tenant owner list.
		gw.RefreshPendingReviewers()
		// Capture WeKnora refresh tokens seen in proxied auth traffic so
		// replays can outlive the 24h access-token expiry.
		if cfg.ReviewReplayRefresh {
			creds, err := NewCredStore(cfg.DataDir, cfg.Upstream)
			if err != nil {
				log.Fatalf("cred store: %v", err)
			}
			gw.creds = creds
		}
	}

	log.Printf("env           %s", cfg.Env)
	log.Printf("listen        %s", cfg.ListenAddr)
	log.Printf("upstream      %s", cfg.Upstream)
	log.Printf("public url    %s", cfg.PublicBaseURL)
	log.Printf("internal url  %s", cfg.InternalBaseURL)
	log.Printf("client id     %s", cfg.ClientID)
	log.Printf("dingtalk app  %s", maskSecret(cfg.DingTalkAppKey))
	log.Printf("sync profile  %v", cfg.SyncProfile)
	log.Printf("email key     %s", cfg.EmailStrategy)
	log.Printf("hide form     %v", cfg.HidePasswordForm)
	log.Printf("login guard   %v", len(cfg.LocalLoginAllowlist) > 0)
	log.Printf("upload review %v (admins=%d max_body=%dMB retention=%dd agent_notify=%v token_ttl=%s group_bot=%v replay_refresh=%v)",
		cfg.ReviewEnabled, len(cfg.ReviewAdmins), cfg.ReviewMaxBodyMB, cfg.ReviewRetentionDays,
		cfg.DingTalkAgentID != "", cfg.ReviewTokenTTL, cfg.ReviewBotWebhook != "", cfg.ReviewReplayRefresh)
	if cfg.MockUser != "" {
		log.Printf("MOCK MODE     every login resolves to %s", cfg.MockUser)
	}

	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           gw.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("ready on %s", cfg.PublicBaseURL)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("serve: %v", err)
	}
}

func maskSecret(s string) string {
	if len(s) <= 8 {
		if s == "" {
			return "(unset)"
		}
		return "****"
	}
	return s[:6] + "..." + s[len(s)-4:]
}
