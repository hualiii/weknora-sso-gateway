package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"weknora-sso-gateway/internal/auth"
	"weknora-sso-gateway/internal/config"
)

func newTestSigner(t *testing.T) *auth.Signer {
	t.Helper()
	signer, err := auth.NewSigner(t.TempDir())
	if err != nil {
		t.Fatalf("auth.NewSigner: %v", err)
	}
	return signer
}

func TestSessionRoundTrip(t *testing.T) {
	signer := newTestSigner(t)

	value, err := signer.SignSession(auth.SessionClaims{UnionID: "u1", Email: "a@b.c", Name: "Alice"})
	if err != nil {
		t.Fatalf("SignSession: %v", err)
	}

	got, err := signer.VerifySession(value)
	if err != nil {
		t.Fatalf("VerifySession: %v", err)
	}
	if got.UnionID != "u1" || got.Email != "a@b.c" || got.Name != "Alice" {
		t.Errorf("roundtrip mismatch: %+v", got)
	}
	if got.Expires == 0 || got.Expires <= time.Now().Unix() {
		t.Errorf("expected future expiry, got %d", got.Expires)
	}
}

func TestSessionTamperAndExpiry(t *testing.T) {
	signer := newTestSigner(t)
	value, _ := signer.SignSession(auth.SessionClaims{Email: "a@b.c"})

	t.Run("tampered payload rejected", func(t *testing.T) {
		body, sig, _ := strings.Cut(value, ".")
		forged := flipBase64Char(body) + "." + sig
		if _, err := signer.VerifySession(forged); err == nil {
			t.Error("tampered session must be rejected")
		}
	})

	t.Run("expired rejected", func(t *testing.T) {
		stale, err := signer.SignSession(auth.SessionClaims{Email: "a@b.c", Expires: time.Now().Add(-time.Minute).Unix()})
		if err != nil {
			t.Fatalf("SignSession: %v", err)
		}
		if _, err := signer.VerifySession(stale); err == nil {
			t.Error("expired session must be rejected")
		}
	})
}

// flipBase64Char flips one character while keeping the payload decodable, so
// the failure is a signature mismatch rather than a decode error.
func flipBase64Char(s string) string {
	if s == "" {
		return "x"
	}
	if s[0] != 'A' {
		return "A" + s[1:]
	}
	return "B" + s[1:]
}

func TestSessionCookieLifecycle(t *testing.T) {
	signer := newTestSigner(t)
	store, err := auth.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("auth.NewStore: %v", err)
	}
	g := &Gateway{cfg: &config.Config{}, store: store, signer: signer}

	mux := http.NewServeMux()
	// Phase 1: issue the cookie like /sso/callback does.
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		claims := auth.SessionClaims{UnionID: "u9", Email: "rev@corp.com", Name: "Reviewer"}
		if err := g.setSessionCookie(w, claims); err != nil {
			t.Errorf("setSessionCookie: %v", err)
		}
	})
	// Phase 2: read it back like a guarded /sso/review call.
	mux.HandleFunc("/check", func(w http.ResponseWriter, r *http.Request) {
		if sess := g.sessionFrom(r); sess == nil || sess.Email != "rev@corp.com" {
			t.Errorf("session roundtrip failed: %+v", sess)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/login")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()

	req, _ := http.NewRequest("GET", srv.URL+"/check", nil)
	for _, c := range resp.Cookies() {
		req.AddCookie(c)
	}
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("guarded call returned %d", resp2.StatusCode)
	}
}

// A reviewer whose browser predates the review feature has no gw_session;
// the first API call carries the SPA's WeKnora token and the gateway must
// verify it upstream and mint the cookie.
func TestBearerBootstrap(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/me" {
			if r.Header.Get("Authorization") != "Bearer weknora-jwt" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"user": map[string]any{"id": "u1", "email": "alice@corp.com", "username": "Alice"},
			}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()

	store, _ := auth.NewStore(t.TempDir())
	g := &Gateway{
		cfg:    &config.Config{Upstream: up.URL},
		store:  store,
		signer: newTestSigner(t),
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/sso/review/api/items", nil)
	req.Header.Set("Authorization", "Bearer weknora-jwt")

	claims := g.bootstrapSession(rec, req)
	if claims == nil {
		t.Fatal("bootstrap must succeed with a valid upstream token")
	}
	if claims.Email != "alice@corp.com" {
		t.Errorf("email = %q", claims.Email)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != gwSessionCookie || cookies[0].Value == "" {
		t.Fatalf("expected gw_session cookie, got %v", cookies)
	}

	// The minted cookie must verify on the next request.
	verify := httptest.NewRequest("GET", "/sso/review/api/items", nil)
	for _, c := range cookies {
		verify.AddCookie(c)
	}
	if sess := g.sessionFrom(verify); sess == nil || sess.Email != "alice@corp.com" {
		t.Errorf("cookie did not verify: %+v", sess)
	}

	// A dead token must not bootstrap.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/sso/review/api/items", nil)
	req2.Header.Set("Authorization", "Bearer expired")
	if claims := g.bootstrapSession(rec2, req2); claims != nil {
		t.Error("bootstrap must fail with an invalid token")
	}
}
