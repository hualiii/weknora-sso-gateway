package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"weknora-sso-gateway/internal/config"
)

// The redirect_uri WeKnora sends points at the native frontend (port 80),
// not at the gateway (:8081). The check must therefore compare hosts only.
func TestRedirectAllowed(t *testing.T) {
	g := &Gateway{cfg: &config.Config{AllowedRedirectHosts: []string{"192.168.10.38"}}}

	allowed := []string{
		"http://192.168.10.38/api/v1/auth/oidc/callback",
		"http://192.168.10.38:80/api/v1/auth/oidc/callback",
		"http://192.168.10.38:8081/api/v1/auth/oidc/callback",
		"https://192.168.10.38/api/v1/auth/oidc/callback",
	}
	for _, u := range allowed {
		if !g.redirectAllowed(u) {
			t.Errorf("expected allowed: %s", u)
		}
	}

	denied := []string{
		"",                                 // empty
		"http://evil.com/cb",               // other host
		"http://192.168.10.39/cb",          // neighbouring host
		"http://192.168.10.38.evil.com/cb", // suffix trick
		"ftp://192.168.10.38/cb",           // bad scheme
		"http:///cb",                       // no host
		"/relative/cb",                     // relative
	}
	for _, u := range denied {
		if g.redirectAllowed(u) {
			t.Errorf("expected denied: %q", u)
		}
	}
}

func TestRedirectAllowedWildcard(t *testing.T) {
	g := &Gateway{cfg: &config.Config{AllowedRedirectHosts: []string{"*.example.com"}}}

	if !g.redirectAllowed("http://a.example.com/cb") {
		t.Error("subdomain should be allowed")
	}
	if !g.redirectAllowed("http://example.com/cb") {
		t.Error("apex should be allowed")
	}
	if g.redirectAllowed("http://example.com.evil.com/cb") {
		t.Error("lookalike host must be denied")
	}
}

// The DingTalk callback follows the origin the user browses WeKnora on, so the
// same install works at 127.0.0.1:8080, localhost:8088 or whatever address the
// page was opened from. Unknown hosts must fall back to PUBLIC_BASE_URL.
func TestCallbackForFollowsRequestOrigin(t *testing.T) {
	g := &Gateway{cfg: &config.Config{
		PublicBaseURL:        "http://192.168.23.128:8080",
		AllowedRedirectHosts: []string{"localhost", "127.0.0.1", "192.168.23.128"},
	}}

	cases := []struct {
		name string
		req  *http.Request
		want string
	}{
		{
			name: "loopback with port",
			req:  httptest.NewRequest("GET", "http://127.0.0.1:8080/sso/authorize", nil),
			want: "http://127.0.0.1:8080/sso/callback",
		},
		{
			name: "localhost default port",
			req:  httptest.NewRequest("GET", "http://localhost/sso/authorize", nil),
			want: "http://localhost/sso/callback",
		},
		{
			name: "lan ip",
			req:  httptest.NewRequest("GET", "http://192.168.23.128:8080/sso/authorize", nil),
			want: "http://192.168.23.128:8080/sso/callback",
		},
		{
			name: "unknown host falls back to PUBLIC_BASE_URL",
			req:  httptest.NewRequest("GET", "http://evil.example.com/sso/authorize", nil),
			want: "http://192.168.23.128:8080/sso/callback",
		},
		{
			name: "x-forwarded-proto https wins",
			req: func() *http.Request {
				r := httptest.NewRequest("GET", "http://127.0.0.1:8080/sso/authorize", nil)
				r.Header.Set("X-Forwarded-Proto", "https")
				return r
			}(),
			want: "https://127.0.0.1:8080/sso/callback",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := g.callbackFor(tc.req); got != tc.want {
				t.Errorf("callbackFor = %q, want %q", got, tc.want)
			}
		})
	}
}
