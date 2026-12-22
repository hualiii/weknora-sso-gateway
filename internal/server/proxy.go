package server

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
// 作用域必须限定在 .login-layout（仅 Login.vue 使用）：网关把 CSS 注入 SPA 的
// index.html，对所有路由生效；不加作用域会把全应用所有 TDesign 表单
// （如"创建空间"弹窗的名称输入框）一起隐藏，表单校验空值后静默失败。
const hideLoginCSS = `<style id="sso-gateway-inject">
.login-layout .t-form__item, .login-layout .submit-button, .login-layout .register-cta, .login-layout .oidc-divider { display: none !important; }
.login-layout .oidc-button { margin-top: 4px; }
</style>`

// oidcOriginHook rewrites the authorization_url inside the /auth/oidc/url
// response to the origin the user is actually browsing, so the DingTalk
// jump (and everything after it) stays on the address they opened WeKnora
// with — 127.0.0.1:8080, localhost:8080, whatever — instead of the fixed
// PUBLIC_BASE_URL baked into the discovery document.
const oidcOriginHook = `<script id="sso-gateway-origin-hook">
(function () {
  var XO = XMLHttpRequest;
  var oOpen = XO.prototype.open, oSend = XO.prototype.send;
  XO.prototype.open = function (m, u) {
    this.__wkUrl = String(u || "");
    return oOpen.apply(this, arguments);
  };
  XO.prototype.send = function () {
    var x = this;
    if (/\/api\/v1\/auth\/oidc\/url(\?|$)/.test(x.__wkUrl || "")) {
      var fix = function () {
        try {
          if (x.readyState !== 4 || x.status !== 200 || x.__wkDone) return;
          x.__wkDone = 1;
          var ct = (x.getResponseHeader("Content-Type") || "").toLowerCase();
          if (ct.indexOf("json") < 0) return;
          var d = JSON.parse(x.responseText);
          var u = d && typeof d.authorization_url === "string" ? d.authorization_url : "";
          if (!u) return;
          var p = new URL(u);
          if (p.origin !== location.origin) {
            p.protocol = location.protocol;
            p.hostname = location.hostname;
            p.port = location.port;
          }
          d.authorization_url = p.toString();
          var s = JSON.stringify(d);
          Object.defineProperty(x, "responseText", { get: function () { return s; }, configurable: 1 });
          Object.defineProperty(x, "response", { get: function () { return s; }, configurable: 1 });
        } catch (e) {}
      };
      var wrap = function (orig) {
        return function () { fix(); return orig && orig.apply(this, arguments); };
      };
      if (typeof x.onloadend === "function") { var f = x.onloadend; x.onloadend = wrap(f); }
      if (typeof x.onreadystatechange === "function") { var g = x.onreadystatechange; x.onreadystatechange = wrap(g); }
    }
    return oSend.apply(this, arguments);
  };
})();
</script>`

func (g *Gateway) handleProxy(w http.ResponseWriter, r *http.Request) {
	// KB ingestion calls are held for creator review before they ever reach
	// WeKnora. Must run before the login guard so review items are captured
	// regardless of the allowlist.
	if g.interceptReview(w, r) {
		return
	}

	// Status polls for the synthetic review ids the holds hand out; keeps the
	// upload panel calm (spinner → done/cancelled) instead of erroring.
	if g.handleKnowledgeBatchPoll(w, r) {
		return
	}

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

	// Token refreshes rotate the pair without naming the user; buffer the
	// small request body so the response capture can attribute the new pair
	// by matching the old refresh token.
	if g.creds != nil && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/refresh" {
		r = stashRefreshRequestBody(r)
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
			// HTML pages get a body injection below, which requires the
			// upstream response in clear text. Static assets keep gzip.
			if isHTMLNavigation(r) {
				req.Header.Del("Accept-Encoding")
				// The gateway mutates HTML bodies (login-form CSS, origin
				// hook, review assets), so upstream validators must never
				// short-circuit the fetch: nginx would answer 304 against
				// the unchanged file and the browser would keep serving its
				// cached copy — with the PREVIOUS injection baked in.
				req.Header.Del("If-None-Match")
				req.Header.Del("If-Modified-Since")
			}
		},
		// WeKnora builds absolute redirects from its FRONTEND_BASE_URL; make
		// them follow the browsing origin so login lands where the user
		// started instead of the configured fixed address.
		ModifyResponse: func(resp *http.Response) error {
			// Passive capture of WeKnora token pairs in auth traffic; never
			// alters the response served to the browser.
			g.captureAuthResponse(resp)
			if loc := resp.Header.Get("Location"); loc != "" {
				if rewritten, ok := g.rewriteLocationToBrowsingOrigin(loc, resp.Request); ok {
					resp.Header.Set("Location", rewritten)
				}
			}
			// Injected page assets (review menu, login tweaks) must never be
			// stuck behind a cached HTML snapshot: force browsers to
			// revalidate the document on every navigation. The validators go
			// too — they describe the upstream FILE, not the mutated body we
			// serve, so honoring them would let a 304 resurrect a stale
			// injection. With no validators, "no-cache" degenerates into a
			// plain full fetch, which is exactly what we want.
			if isHTMLNavigation(r) {
				resp.Header.Set("Cache-Control", "no-cache")
				resp.Header.Set("Pragma", "no-cache")
				resp.Header.Del("Expires")
				resp.Header.Del("Etag")
				resp.Header.Del("Last-Modified")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("upstream error for %s: %v", r.URL.Path, err)
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}

	if !isHTMLNavigation(r) {
		proxy.ServeHTTP(w, r)
		return
	}

	writer := newInjectWriter(w)
	proxy.ServeHTTP(writer, r)
	writer.finish(g.cfg.HidePasswordForm, g.reviewInjectedAssets())
}

// rewriteLocationToBrowsingOrigin turns an absolute Location that points at
// PUBLIC_BASE_URL back to the origin the browser used for this request. The
// proxy Director stashes the original host/proto in X-Forwarded-* headers.
// Non-matching targets (DingTalk, external links, relative paths) pass
// through untouched.
func (g *Gateway) rewriteLocationToBrowsingOrigin(loc string, req *http.Request) (string, bool) {
	public, err := url.Parse(g.cfg.PublicBaseURL)
	if err != nil || public.Host == "" {
		return loc, false
	}
	target, err := url.Parse(loc)
	if err != nil || target.Host == "" || target.Host != public.Host {
		return loc, false
	}
	scheme := req.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		scheme = "http"
	}
	host := req.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = public.Host
	}
	target.Scheme = scheme
	target.Host = host
	return target.String(), true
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

func (w *injectWriter) finish(hidePasswordForm bool, reviewAssets string) {
	if !w.buffering {
		return
	}
	body := w.buf.String()
	if idx := strings.LastIndex(body, "</head>"); idx >= 0 {
		// The origin hook always goes in — it is what keeps the DingTalk
		// jump on the browsing origin. The password-form CSS is optional.
		// The review menu assets ride along when the feature is enabled.
		inject := oidcOriginHook
		if hidePasswordForm {
			inject += hideLoginCSS
		}
		inject += reviewAssets
		body = body[:idx] + inject + body[idx:]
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
