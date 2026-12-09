package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// hideLoginCSS strips the password form so only the DingTalk button remains.
// Selectors target the rendered TDesign classes, not the Vue components.
const hideLoginCSS = `<style id="sso-gateway-inject">
.t-form__item, .submit-button, .register-cta, .oidc-divider { display: none !important; }
.oidc-button { margin-top: 4px; }
</style>`

func (g *Gateway) handleProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/login" {
		if !g.passwordLoginAllowed(r) {
			log.Printf("password login blocked for a non-allowlisted account")
			writeJSON(w, http.StatusForbidden, map[string]any{
				"success": false,
				"message": "Password sign-in is disabled. Please sign in with DingTalk.",
			})
			return
		}
	}

	target, err := url.Parse(g.cfg.Upstream)
	if err != nil {
		http.Error(w, "bad upstream", http.StatusInternalServerError)
		return
	}

	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			originalHost := req.Host
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.Host = target.Host
			if _, ok := req.Header["User-Agent"]; !ok {
				req.Header.Set("User-Agent", "")
			}
			req.Header.Set("X-Forwarded-Host", originalHost)
			req.Header.Set("X-Forwarded-Proto", schemeOf(r))
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("upstream error for %s: %v", r.URL.Path, err)
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}

	if !g.cfg.HidePasswordForm || !isHTMLNavigation(r) {
		proxy.ServeHTTP(w, r)
		return
	}

	writer := newInjectWriter(w)
	proxy.ServeHTTP(writer, r)
	writer.finish()
}

// isHTMLNavigation limits injection to top-level page loads, so API calls and
// asset requests pass straight through untouched.
func isHTMLNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	accept := r.Header.Get("Accept")
	return accept == "" || strings.Contains(accept, "text/html")
}

// passwordLoginAllowed implements the emergency backdoor: only listed accounts
// may still authenticate with a password. An empty list leaves login open.
func (g *Gateway) passwordLoginAllowed(r *http.Request) bool {
	if len(g.cfg.LocalLoginAllowlist) == 0 {
		return true
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))

	var payload struct {
		Email    string `json:"email"`
		Username string `json:"username"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}

	identity := strings.ToLower(strings.TrimSpace(payload.Email))
	if identity == "" {
		identity = strings.ToLower(strings.TrimSpace(payload.Username))
	}
	for _, allowed := range g.cfg.LocalLoginAllowlist {
		if identity == allowed {
			return true
		}
	}
	return false
}

// injectWriter buffers only text/html responses so the login page can be
// rewritten. Everything else — SSE streams included — passes through with
// Flush preserved.
type injectWriter struct {
	http.ResponseWriter
	buf       bytes.Buffer
	buffering bool
	decided   bool
	status    int
}

func newInjectWriter(w http.ResponseWriter) *injectWriter {
	return &injectWriter{ResponseWriter: w, status: http.StatusOK}
}

func (w *injectWriter) WriteHeader(code int) {
	if w.decided {
		return
	}
	w.decided = true
	w.status = code
	if strings.Contains(w.Header().Get("Content-Type"), "text/html") {
		w.buffering = true
		// The injected <style> changes the body length, so the upstream
		// Content-Length must go. Without this the browser truncates the
		// page at the original byte count.
		w.Header().Del("Content-Length")
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *injectWriter) Write(p []byte) (int, error) {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	if w.buffering {
		return w.buf.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *injectWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok && !w.buffering {
		flusher.Flush()
	}
}

func (w *injectWriter) finish() {
	if !w.buffering {
		return
	}
	body := w.buf.String()
	if idx := strings.LastIndex(body, "</head>"); idx >= 0 {
		body = body[:idx] + hideLoginCSS + body[idx:]
	}
	// The upstream's Content-Length only lands in the header map once the
	// reverse proxy copies the response headers, which may happen after
	// WriteHeader. Strip it again right before committing, otherwise the
	// browser truncates the page at the upstream's original byte count.
	w.Header().Del("Content-Length")
	w.ResponseWriter.WriteHeader(w.status)
	_, _ = w.ResponseWriter.Write([]byte(body))
}

func schemeOf(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		return proto
	}
	return "http"
}
