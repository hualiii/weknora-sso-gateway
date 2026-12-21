package main

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// gwSessionCookie is the browser session the gateway issues after a successful
// DingTalk login. WeKnora keeps its own JWT for API calls; this cookie only
// guards the gateway's own surfaces (/sso/review). Keeping the two separate
// means the gateway never has to understand WeKnora's HS256 tokens.
const gwSessionCookie = "gw_session"

// gwSessionTTL deliberately matches a working day. Reviewers re-login through
// DingTalk at most twice a day; approvals themselves never depend on this
// cookie because the replay uses the uploader's captured credentials.
const gwSessionTTL = 12 * time.Hour

// SessionClaims is the signed payload inside gw_session. The email is the same
// value WeKnora stores in users.email (resolveEmail), which is what lets the
// review page match the browser against the KB creator resolved from the
// tenant member list.
type SessionClaims struct {
	UnionID string `json:"u"`
	Email   string `json:"e"`
	Name    string `json:"n"`
	Expires int64  `json:"x"`
}

func (s *Signer) SignSession(c SessionClaims) (string, error) {
	if c.Expires == 0 {
		c.Expires = time.Now().Add(gwSessionTTL).Unix()
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	body := b64(raw)
	return body + "." + b64(s.mac(body)), nil
}

// VerifySession checks signature and expiry. Structurally identical to
// VerifyState but with a different lifetime, so the two stay separate types.
func (s *Signer) VerifySession(value string) (*SessionClaims, error) {
	parts := strings.Split(value, ".")
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed session")
	}
	if !hmac.Equal([]byte(parts[1]), []byte(b64(s.mac(parts[0])))) {
		return nil, fmt.Errorf("session signature mismatch")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("session decode failed: %w", err)
	}
	var c SessionClaims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("session parse failed: %w", err)
	}
	if time.Now().Unix() > c.Expires {
		return nil, fmt.Errorf("session expired")
	}
	return &c, nil
}

// sessionFrom extracts the gateway session from the request cookies, or nil
// when absent/invalid.
func (g *Gateway) sessionFrom(r *http.Request) *SessionClaims {
	cookie, err := r.Cookie(gwSessionCookie)
	if err != nil || cookie.Value == "" {
		return nil
	}
	claims, err := g.signer.VerifySession(cookie.Value)
	if err != nil {
		return nil
	}
	return claims
}

// setSessionCookie issues a fresh session on the response.
func (g *Gateway) setSessionCookie(w http.ResponseWriter, claims SessionClaims) error {
	value, err := g.signer.SignSession(claims)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     gwSessionCookie,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(gwSessionTTL.Seconds()),
	})
	return nil
}

// sessionKey carries the resolved SessionClaims through the request context
// so handlers never need to re-read cookies (a bootstrapped session lives
// only in the response until the browser sends it back).
type ctxKey int

const sessionCtxKey ctxKey = 0

// sessionOf returns the claims withSession resolved for this request.
func sessionOf(r *http.Request) *SessionClaims {
	sess, _ := r.Context().Value(sessionCtxKey).(*SessionClaims)
	return sess
}

// withSession guards the gateway's own JSON APIs. Order of recognition:
//
//  1. a valid gw_session cookie (issued at /sso/callback), or
//  2. a WeKnora Bearer token in the Authorization header — the review page
//     sends the SPA's localStorage token on its first call; we verify it
//     against WeKnora (/api/v1/auth/me, WeKnora validates its own JWT) and
//     mint the session cookie on the spot. This is what lets reviewers who
//     logged in before the review feature existed (or through the password
//     allowlist) use the console without re-logging-in.
//
// Without either, the caller gets a JSON 401 the page renders inline.
func (g *Gateway) withSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := g.sessionFrom(r)
		if sess == nil {
			bootstrapped := g.bootstrapSession(w, r)
			if bootstrapped == nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{
					"success": false,
					"message": "请先登录 WeKnora 后再访问审核页",
				})
				return
			}
			sess = bootstrapped
		}
		next(w, r.WithContext(context.WithValue(r.Context(), sessionCtxKey, sess)))
	}
}

// bootstrapSession validates the caller's WeKnora Bearer token upstream and,
// when it checks out, issues the gateway session cookie. Returns the freshly
// minted claims, or nil when there is no token or it does not validate.
func (g *Gateway) bootstrapSession(w http.ResponseWriter, r *http.Request) *SessionClaims {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	status, uploader := g.fetchUploader(ctx, auth)
	if status != http.StatusOK || uploader.Email == "" {
		return nil
	}
	claims := SessionClaims{
		Email: uploader.Email,
		Name:  uploader.Name,
	}
	if err := g.setSessionCookie(w, claims); err != nil {
		log.Printf("review: failed to bootstrap session cookie: %v", err)
		return nil
	}
	return &claims
}
