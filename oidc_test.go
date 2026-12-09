package main

import "testing"

// The redirect_uri WeKnora sends points at the native frontend (port 80),
// not at the gateway (:8081). The check must therefore compare hosts only.
func TestRedirectAllowed(t *testing.T) {
	g := &Gateway{cfg: &Config{AllowedRedirectHosts: []string{"192.168.10.38"}}}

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
	g := &Gateway{cfg: &Config{AllowedRedirectHosts: []string{"*.example.com"}}}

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
