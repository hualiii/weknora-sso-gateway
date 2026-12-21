package auth

import (
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// SessionTTL deliberately matches a working day. Reviewers re-login through
// DingTalk at most twice a day; approvals themselves never depend on this
// cookie because the replay uses the uploader's captured credentials.
const SessionTTL = 12 * time.Hour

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
		c.Expires = time.Now().Add(SessionTTL).Unix()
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
