package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"weknora-sso-gateway/internal/auth"
	"weknora-sso-gateway/internal/config"
	"weknora-sso-gateway/internal/creds"
	"weknora-sso-gateway/internal/dingtalk"
	"weknora-sso-gateway/internal/reviewstore"
)

// recordedRequest is what the fake upstream saw.
type recordedRequest struct {
	Method string
	Path   string
	Header http.Header
	Body   string
}

// upstreamRecorder records every request and serves canned WeKnora answers.
type upstreamRecorder struct {
	mu   sync.Mutex
	seen []recordedRequest
	srv  *httptest.Server
}

func (u *upstreamRecorder) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.seen)
}

func (u *upstreamRecorder) last() recordedRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.seen[len(u.seen)-1]
}

// newUpstreamRecorder serves the metadata endpoints WeKnora would answer for
// uploader alice@corp.com (user-42) owning kb-1 in tenant 7, and echoes any
// other path back 200 (standing in for the ingestion endpoint).
func newUpstreamRecorder(t *testing.T) *upstreamRecorder {
	t.Helper()
	u := &upstreamRecorder{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.seen = append(u.seen, recordedRequest{
			Method: r.Method, Path: r.URL.Path,
			Header: r.Header.Clone(), Body: string(body),
		})
		u.mu.Unlock()

		switch {
		case r.URL.Path == "/api/v1/auth/me":
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"id": "user-42", "email": "alice@corp.com", "username": "Alice",
			}})
		case r.URL.Path == "/api/v1/knowledge-bases/kb-1":
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"id": "kb-1", "name": "产品知识库", "type": "document",
				"tenant_id": 7, "creator_id": "user-42",
			}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/tenants/7/members"):
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"members": []map[string]any{
					{"user_id": "user-42", "email": "ALICE@corp.com", "username": "Alice", "role": "owner"},
					{"user_id": "user-77", "email": "bob@corp.com", "username": "Bob", "role": "owner"},
					{"user_id": "user-88", "email": "carol@corp.com", "username": "Carol", "role": "contributor"},
				},
			}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/knowledge/kid-9"):
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"knowledge_base_id": "kb-1", "title": "旧版手册",
			}})
		case r.URL.Path == "/api/v1/knowledge/batch":
			// Real ids come back as knowledge rows, matching GetKnowledgeBatch.
			writeJSON(w, 200, map[string]any{"success": true, "data": []map[string]any{
				{"id": "real-1", "parse_status": "completed"},
			}})
		default:
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{"echo": r.URL.Path}})
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// newReviewGateway wires a Gateway around an upstream recorder.
func newReviewGateway(t *testing.T) (*Gateway, *reviewstore.ReviewStore, *upstreamRecorder) {
	t.Helper()
	up := newUpstreamRecorder(t)

	store, err := auth.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("auth.NewStore: %v", err)
	}
	reviews, err := reviewstore.NewReviewStore(t.TempDir(), 200, 30)
	if err != nil {
		t.Fatalf("reviewstore.NewReviewStore: %v", err)
	}
	g := &Gateway{
		cfg: &config.Config{
			ReviewEnabled:   true,
			ReviewMaxBodyMB: 200,
			ReviewAdmins:    []string{"boss@corp.com"},
			Upstream:        up.srv.URL,
			PublicBaseURL:   "http://192.168.23.128:8080",
			ReviewTokenTTL:  7 * 24 * time.Hour,
		},
		store:  store,
		signer: newTestSigner(t),
		review: reviews,
	}
	return g, reviews, up
}

func newTestSession(t *testing.T, g *Gateway, email string) *http.Cookie {
	t.Helper()
	value, err := g.signer.SignSession(auth.SessionClaims{UnionID: "u", Email: email, Name: email})
	if err != nil {
		t.Fatalf("SignSession: %v", err)
	}
	return &http.Cookie{Name: gwSessionCookie, Value: value}
}

// hold submits an ingestion request through interceptReview.
func hold(t *testing.T, g *Gateway, method, path, body, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer weknora-jwt")
	req.Header.Set("X-Tenant-ID", "7")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	g.interceptReview(rec, req)
	return rec
}

// tests -------------------------------------------------------------------------------

func TestShouldIntercept(t *testing.T) {
	cases := []struct {
		method, path string
		wantKind     string
	}{
		{"POST", "/api/v1/knowledge-bases/kb-1/knowledge/file", "file"},
		{"POST", "/api/v1/knowledge-bases/kb-1/knowledge/url", "url"},
		{"POST", "/api/v1/knowledge-bases/kb-1/knowledge/manual", "manual"},
		{"PUT", "/api/v1/knowledge-bases/kb-1/knowledge/manual/kid-9", "manual-update"},
		{"PUT", "/api/v1/knowledge/manual/kid-9", "manual-update"},
		{"POST", "/api/v1/knowledge-bases/kb-1/faq/entry", "faq"},
		{"POST", "/api/v1/knowledge-bases/kb-1/faq/entries", "faq"},
		{"POST", "/api/v1/knowledgebase/kb-1/wiki/pages", "wiki"},
	}
	for _, tc := range cases {
		got := shouldIntercept(tc.method, tc.path)
		if got == nil || got.Kind != tc.wantKind {
			t.Errorf("%s %s: want kind %s, got %+v", tc.method, tc.path, tc.wantKind, got)
		}
	}

	passthrough := []string{
		"GET /api/v1/knowledge-bases/kb-1/knowledge",                    // list
		"POST /api/v1/knowledge-bases/kb-1/knowledge/kid-9/reparse",     // retry of ingested doc
		"POST /api/v1/knowledge-bases/kb-1/knowledge/batch-reparse",     // batch retry
		"PUT /api/v1/knowledge-bases/kb-1/faq/entries/entry-1",          // faq edit
		"PATCH /api/v1/knowledge-bases/kb-1/faq/entries",                // faq batch edit
		"DELETE /api/v1/knowledge-bases/kb-1/knowledge/kid-9",           // delete
		"POST /api/v1/knowledge-bases/kb-1/faq/entries/entry-1/similar", // faq edit
		"POST /api/v1/knowledge-bases/kb-1/wiki/pages/p1/revert",        // wiki revert
		"POST /api/v1/auth/login",                                       // unrelated
		"POST /api/v1/knowledge-bases/kb-1/knowledge/file/rename",       // not a real route
		"POST /api/v1/knowledge-bases/kb-1/knowledge/folders",           // folder ops
		"POST /api/v1/knowledgebase/kb-1/wiki/folders",                  // folder ops
	}
	for _, spec := range passthrough {
		parts := strings.SplitN(spec, " ", 2)
		if got := shouldIntercept(parts[0], parts[1]); got != nil {
			t.Errorf("%s must pass through, got %+v", spec, got)
		}
	}
}

// A file upload must be held: uploader gets 403, nothing reaches the
// ingestion path, and the item carries the full context (uploader, KB,
// reviewer resolved from the member list with a case-insensitive email).
func TestInterceptHoldsFileUpload(t *testing.T) {
	g, reviews, up := newReviewGateway(t)

	body := "--BOUNDARY\r\nContent-Disposition: form-data; name=\"file\"; filename=\"spec.md\"\r\n" +
		"Content-Type: text/markdown\r\n\r\nhello world\r\n--BOUNDARY--\r\n"
	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/file",
		body, "multipart/form-data; boundary=BOUNDARY")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp struct {
		Success bool   `json:"success"`
		Code    string `json:"code"`
		Data    struct {
			ID          string `json:"id"`
			ParseStatus string `json:"parse_status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode hold response: %v", err)
	}
	if resp.Code != "PENDING_REVIEW" {
		t.Errorf("code = %s", resp.Code)
	}
	// The hold is success-shaped on purpose: the SPA upload panel must treat
	// it as a completed transfer (requirement: no error on submission).
	if !resp.Success {
		t.Errorf("hold response must be success:true, got %+v", resp)
	}
	if !strings.HasPrefix(resp.Data.ID, "gw-review-") || resp.Data.ParseStatus != "pending" {
		t.Errorf("synthetic id missing: %+v", resp.Data)
	}

	items := reviews.List(reviewstore.ReviewPending)
	if len(items) != 1 {
		t.Fatalf("pending items = %d, want 1", len(items))
	}
	item := items[0]
	if item.KBName != "产品知识库" || item.KBID != "kb-1" {
		t.Errorf("kb context missing: %+v", item)
	}
	if item.UploaderEmail != "alice@corp.com" || item.UploaderName != "Alice" {
		t.Errorf("uploader unresolved: %+v", item)
	}
	// Member list deliberately returns the email upper-cased; the resolved
	// space owners must be lower-cased so session matching works, and every
	// owner (not just the KB creator) lands in the reviewer list.
	if len(item.ReviewerEmails) != 2 {
		t.Fatalf("reviewer emails = %v, want 2 owners", item.ReviewerEmails)
	}
	if item.ReviewerEmails[0] != "alice@corp.com" || item.ReviewerEmails[1] != "bob@corp.com" {
		t.Errorf("reviewer emails mismatch: %+v", item.ReviewerEmails)
	}
	if len(item.ReviewerNames) != 2 || item.ReviewerNames[0] != "Alice" || item.ReviewerNames[1] != "Bob" {
		t.Errorf("reviewer names mismatch: %+v", item.ReviewerNames)
	}
	if item.Title != "spec.md" {
		t.Errorf("title = %q, want spec.md", item.Title)
	}

	raw, err := os.ReadFile(item.BodyFile)
	if err != nil {
		t.Fatalf("spool missing: %v", err)
	}
	if string(raw) != body {
		t.Errorf("spooled body differs:\n%q\n%q", raw, body)
	}

	// The ingestion endpoint must never have been contacted; only the three
	// metadata reads (auth/me, kb detail, members) may appear.
	for _, seen := range up.seen[:up.count()] {
		if strings.HasSuffix(seen.Path, "/knowledge/file") {
			t.Errorf("ingestion endpoint was contacted: %s", seen.Path)
		}
	}
}

// Draft manual knowledge never parses, so it flows through with the body
// restored; only status=publish is held.
func TestManualDraftPassesThroughPublishHeld(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	draft := `{"title":"草稿","content":"# 内容","status":"draft"}`
	req := httptest.NewRequest("POST", "/api/v1/knowledge-bases/kb-1/knowledge/manual", strings.NewReader(draft))
	req.Header.Set("Authorization", "Bearer weknora-jwt")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if g.interceptReview(rec, req) {
		t.Fatal("draft must pass through")
	}
	if len(reviews.List("")) != 0 {
		t.Errorf("draft must not create an item")
	}
	restored, _ := io.ReadAll(req.Body)
	if string(restored) != draft {
		t.Errorf("body not restored: %q", restored)
	}

	rec2 := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/manual",
		`{"title":"发布稿","content":"# 内容","status":"publish"}`, "application/json")
	if rec2.Code != http.StatusOK {
		t.Fatalf("publish must be held, got %d", rec2.Code)
	}
	if len(reviews.List(reviewstore.ReviewPending)) != 1 {
		t.Errorf("publish must create exactly one item")
	}
}

// A legacy manual publish (no KB in the URL) resolves the KB through the
// knowledge API and still finds the reviewer.
func TestLegacyManualUpdateResolvesKB(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	rec := hold(t, g, "PUT", "/api/v1/knowledge/manual/kid-9",
		`{"title":"旧版手册","content":"x","status":"publish"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy publish must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]
	if item.KBID != "kb-1" || item.Title != "旧版手册" {
		t.Errorf("legacy resolution wrong: %+v", item)
	}
	if len(item.ReviewerEmails) != 2 || item.ReviewerEmails[0] != "alice@corp.com" {
		t.Errorf("reviewer = %v", item.ReviewerEmails)
	}
}

// Approve replays the exact bytes with the captured credentials; the upstream
// ingestion endpoint sees them and the item turns approved with the spool
// deleted.
func TestApproveReplaysOriginalRequest(t *testing.T) {
	g, reviews, up := newReviewGateway(t)

	body := `{"title":"发布稿","content":"# 内容","status":"publish"}`
	rec := hold(t, g, "PUT", "/api/v1/knowledge-bases/kb-1/knowledge/manual/kid-9",
		body, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("publish update must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	cookie := newTestSession(t, g, "alice@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq.AddCookie(cookie)
	ok, msg := g.ApproveItem(g.sessionFrom(httpReq), item.ID)
	if !ok {
		t.Fatalf("approve failed: %s", msg)
	}

	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewApproved {
		t.Errorf("status = %s, want approved", got.Status)
	}
	if _, err := os.Stat(item.BodyFile); !os.IsNotExist(err) {
		t.Errorf("spool must be deleted after approval, err=%v", err)
	}

	// The last upstream hit is the replay.
	replay := up.last()
	if !strings.HasSuffix(replay.Path, "/knowledge/manual/kid-9") {
		t.Fatalf("replay path = %s", replay.Path)
	}
	if replay.Header.Get("Authorization") != "Bearer weknora-jwt" || replay.Header.Get("X-Tenant-ID") != "7" {
		t.Errorf("replay credentials missing: %v %v", replay.Header.Get("Authorization"), replay.Header.Get("X-Tenant-ID"))
	}
	if replay.Body != body {
		t.Errorf("replay body = %q, want %q", replay.Body, body)
	}
}

// Approving when the uploader's token has died (upstream 401) must expire the
// item and delete the spool — never park it as pending forever.
func TestApproveWithDeadTokenExpires(t *testing.T) {
	g, reviews, up := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/a.pdf"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("url import must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	// Point the gateway at a 401-ing upstream for the replay only: swap
	// Upstream to a stub that always 401s on ingestion paths.
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/knowledge/") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{}})
	}))
	defer stub.Close()
	g.cfg.Upstream = stub.URL
	t.Cleanup(func() { g.cfg.Upstream = up.srv.URL })

	cookie := newTestSession(t, g, "boss@corp.com") // admin decides
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq.AddCookie(cookie)
	ok, msg := g.ApproveItem(g.sessionFrom(httpReq), item.ID)
	if ok {
		t.Fatal("approve must fail when upstream says 401")
	}
	if !strings.Contains(msg, "失效") {
		t.Errorf("message should mention credential expiry: %s", msg)
	}
	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewExpired {
		t.Errorf("status = %s, want expired", got.Status)
	}
	if _, err := os.Stat(item.BodyFile); !os.IsNotExist(err) {
		t.Errorf("spool must be deleted on expiry, err=%v", err)
	}
}

// A retryable upstream failure must leave the item pending with the error
// recorded, so the reviewer can simply try again.
func TestReplayFailureKeepsPending(t *testing.T) {
	g, reviews, up := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/faq/entries",
		`{"entries":[{"question":"q","answer":"a"}]}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("faq batch must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer dead.Close()
	orig := g.cfg.Upstream
	g.cfg.Upstream = dead.URL

	cookie := newTestSession(t, g, "alice@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq.AddCookie(cookie)
	ok, msg := g.ApproveItem(g.sessionFrom(httpReq), item.ID)
	if ok {
		t.Fatal("approve must fail when upstream 500s")
	}
	if !strings.Contains(msg, "500") {
		t.Errorf("message = %s", msg)
	}
	g.cfg.Upstream = orig

	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewPending {
		t.Errorf("status = %s, want pending after retryable failure", got.Status)
	}
	if got := reviews.Get(item.ID); got.LastError == "" {
		t.Errorf("last error must be recorded")
	}

	// Second attempt against the healthy upstream succeeds.
	httpReq2 := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq2.AddCookie(cookie)
	if ok, msg := g.ApproveItem(g.sessionFrom(httpReq2), item.ID); !ok {
		t.Fatalf("retry failed: %s", msg)
	}
	_ = up
}

// holdSharedSpace submits an ingestion request the way the SPA sends it from
// a shared space: no X-Tenant-ID header at all (WeKnora resolves the tenant
// from the JWT claim and authorizes the KB through its share grant).
func holdSharedSpace(t *testing.T, g *Gateway, method, path, body, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer weknora-jwt")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	g.interceptReview(rec, req)
	return rec
}

// Regression: a shared-space upload (no X-Tenant-ID from the browser) must be
// replayed without the header too. Fabricating one from kb.TenantID forces
// WeKnora's workspace-switch check, which demands a membership row the shared
// space uploader does not have — the 403 behind the bogus "上传者登录凭证已
// 过期" reports.
func TestSharedSpaceHoldReplaysWithoutTenantHeader(t *testing.T) {
	g, reviews, up := newReviewGateway(t)

	rec := holdSharedSpace(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/shared.pdf"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("shared-space upload must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]
	if item.TenantID != "" {
		t.Fatalf("held item must not fabricate a tenant header, got %q", item.TenantID)
	}

	cookie := newTestSession(t, g, "boss@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq.AddCookie(cookie)
	if ok, msg := g.ApproveItem(g.sessionFrom(httpReq), item.ID); !ok {
		t.Fatalf("approve failed: %s", msg)
	}

	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewApproved {
		t.Errorf("status = %s, want approved", got.Status)
	}
	replay := up.last()
	if replay.Header.Get("X-Tenant-ID") != "" {
		t.Errorf("replay must not invent X-Tenant-ID, got %q", replay.Header.Get("X-Tenant-ID"))
	}
	if replay.Header.Get("Authorization") != "Bearer weknora-jwt" {
		t.Errorf("replay credentials missing: %v", replay.Header.Get("Authorization"))
	}
}

// Regression: an item held by an older build carries an X-Tenant-ID the
// browser never sent. When WeKnora 403s the workspace switch, the gateway
// must drop the header and retry — taking the shared-KB grant path the
// uploader's own browser would use — instead of marking the item expired.
func TestApproveForbiddenRetriesWithoutTenantHeader(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/legacy.pdf"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("upload must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	// Stub upstream: the ingestion endpoint 403s exactly when the replay
	// forces an X-Tenant-ID workspace switch — the production behavior for
	// an uploader without a membership row. Everything else answers 200.
	var hitsMu sync.Mutex
	var ingestionHits []http.Header
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/knowledge/") {
			hitsMu.Lock()
			ingestionHits = append(ingestionHits, r.Header.Clone())
			hitsMu.Unlock()
			if r.Header.Get("X-Tenant-ID") != "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{"id": "k-1"}})
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{}})
	}))
	defer stub.Close()
	g.cfg.Upstream = stub.URL

	cookie := newTestSession(t, g, "boss@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq.AddCookie(cookie)
	if ok, msg := g.ApproveItem(g.sessionFrom(httpReq), item.ID); !ok {
		t.Fatalf("approve should succeed after dropping the fabricated header: %s", msg)
	}
	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewApproved {
		t.Errorf("status = %s, want approved", got.Status)
	}
	hitsMu.Lock()
	defer hitsMu.Unlock()
	if len(ingestionHits) != 2 {
		t.Fatalf("ingestion hits = %d, want 2 (with header, then without)", len(ingestionHits))
	}
	if ingestionHits[0].Get("X-Tenant-ID") == "" || ingestionHits[1].Get("X-Tenant-ID") != "" {
		t.Errorf("retry sequence wrong: first=%q second=%q",
			ingestionHits[0].Get("X-Tenant-ID"), ingestionHits[1].Get("X-Tenant-ID"))
	}
}

// Regression: a genuine permission denial (share revoked, uploader removed
// from the space) must NOT be reported as expired credentials. The item
// stays pending — approvable once access is restored — and the reviewer sees
// the real cause.
func TestApproveForbiddenKeepsPendingWithPermissionError(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/x.pdf"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("upload must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/knowledge/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{}})
	}))
	defer stub.Close()
	g.cfg.Upstream = stub.URL

	cookie := newTestSession(t, g, "boss@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq.AddCookie(cookie)
	ok, msg := g.ApproveItem(g.sessionFrom(httpReq), item.ID)
	if ok {
		t.Fatal("approve must fail when upstream denies permission")
	}
	if strings.Contains(msg, "过期") || strings.Contains(msg, "凭证") {
		t.Errorf("permission failure must not be reported as credential expiry: %s", msg)
	}
	if !strings.Contains(msg, "权限") {
		t.Errorf("message should name the permission problem: %s", msg)
	}
	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewPending {
		t.Errorf("status = %s, want pending (retryable once access is restored)", got.Status)
	}
	if got := reviews.Get(item.ID); got.LastError == "" {
		t.Errorf("last error must be recorded")
	}
	if _, err := os.Stat(item.BodyFile); err != nil {
		t.Errorf("spool must be kept for retry, err=%v", err)
	}
}

// Regression for the credential-chain redesign: the uploader's token has
// died and cannot be refreshed, but the approver is logged into WeKnora
// right now. Ingestion must fall back to the approver's credentials and
// succeed instead of reporting "上传者登录凭证已过期".
func TestApproveFallsBackToApproverCredentials(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	creds, err := creds.NewCredStore(t.TempDir(), g.cfg.Upstream)
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}
	g.creds = creds
	// The approver (space owner bob) is actively using WeKnora through the
	// gateway, so the store holds a live token for them.
	creds.Observe("bob@corp.com", "approver-live-token", "approver-refresh")

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/late.pdf"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("upload must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	// Stub upstream: only the uploader's captured bearer is dead (401, and
	// nothing to refresh); any other identity ingests fine.
	var hitsMu sync.Mutex
	var authUsed []string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/knowledge/") {
			hitsMu.Lock()
			authUsed = append(authUsed, r.Header.Get("Authorization"))
			hitsMu.Unlock()
			if r.Header.Get("Authorization") == "Bearer weknora-jwt" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{"id": "k-2"}})
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{}})
	}))
	defer stub.Close()
	g.cfg.Upstream = stub.URL

	cookie := newTestSession(t, g, "bob@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq.AddCookie(cookie)
	if ok, msg := g.ApproveItem(g.sessionFrom(httpReq), item.ID); !ok {
		t.Fatalf("approve must succeed on approver credentials: %s", msg)
	}
	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewApproved {
		t.Errorf("status = %s, want approved", got.Status)
	}
	hitsMu.Lock()
	defer hitsMu.Unlock()
	if len(authUsed) != 2 {
		t.Fatalf("ingestion attempts = %d, want 2 (uploader then approver)", len(authUsed))
	}
	if authUsed[0] != "Bearer weknora-jwt" || authUsed[1] != "Bearer approver-live-token" {
		t.Errorf("credential chain wrong: %v", authUsed)
	}
}

// Regression: a shared-space uploader has no membership in the KB's
// workspace, so WeKnora 403s their tenant-member list and the space owners
// could not be resolved — reviewers came out empty and the DingTalk approval
// card was never pushed. The gateway must retry the lookup under another
// captured credential (the space owner's own live token) before falling back.
func TestReviewersResolvedViaCapturedCredential(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	creds, err := creds.NewCredStore(t.TempDir(), "http://unused")
	if err != nil {
		t.Fatalf("NewCredStore: %v", err)
	}
	g.creds = creds
	creds.Observe("bob@corp.com", "bob-live-token", "bob-refresh")

	// The uploader's token cannot read the tenant member list (no
	// membership in the KB's workspace); every other identity can.
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"id": "user-42", "email": "alice@corp.com", "username": "Alice",
			}})
		case r.URL.Path == "/api/v1/knowledge-bases/kb-1":
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"id": "kb-1", "name": "共享库", "type": "document",
				"tenant_id": 7, "creator_id": "user-77",
			}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/tenants/7/members"):
			if r.Header.Get("Authorization") == "Bearer weknora-jwt" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"members": []map[string]any{
					{"user_id": "user-77", "email": "bob@corp.com", "username": "Bob", "role": "owner"},
				},
			}})
		default:
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{}})
		}
	}))
	defer stub.Close()
	g.cfg.Upstream = stub.URL

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/s.pdf"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("upload must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]
	if len(item.ReviewerEmails) == 0 {
		t.Fatal("reviewers must be resolved via the captured credential, got none")
	}
	if item.ReviewerEmails[0] != "bob@corp.com" {
		t.Errorf("reviewers = %v, want the space owner bob", item.ReviewerEmails)
	}
}

// With no other captured identity able to read the member list, the admins
// take over as reviewers so the approval card still goes out.
func TestReviewersFallbackToAdmins(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"id": "user-42", "email": "alice@corp.com", "username": "Alice",
			}})
		case r.URL.Path == "/api/v1/knowledge-bases/kb-1":
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{
				"id": "kb-1", "name": "共享库", "type": "document",
				"tenant_id": 7, "creator_id": "user-77",
			}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/tenants/7/members"):
			w.WriteHeader(http.StatusForbidden)
		default:
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{}})
		}
	}))
	defer stub.Close()
	g.cfg.Upstream = stub.URL

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/s.pdf"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("upload must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]
	if len(item.ReviewerEmails) != 1 || item.ReviewerEmails[0] != "boss@corp.com" {
		t.Errorf("reviewers = %v, want REVIEW_ADMINS fallback [boss@corp.com]", item.ReviewerEmails)
	}
	if !item.IsReviewer("boss@corp.com") {
		t.Error("admin must be allowed to decide on the fallback item")
	}
}

// holdFile submits a multipart file upload (the folder-upload shape).
func holdFile(t *testing.T, g *Gateway, filename, content string) *httptest.ResponseRecorder {
	t.Helper()
	body := "--BOUNDARY\r\nContent-Disposition: form-data; name=\"file\"; filename=\"" + filename + "\"\r\n" +
		"Content-Type: text/plain\r\n\r\n" + content + "\r\n--BOUNDARY--\r\n"
	return hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/file",
		body, "multipart/form-data; boundary=BOUNDARY")
}

// A folder upload lands as a burst of file POSTs; they must join one batch
// and ONE approve on the root ingests every member — not one approval per
// file.
func TestFolderUploadBatchesIntoOneApproval(t *testing.T) {
	g, reviews, up := newReviewGateway(t)

	for _, name := range []string{"a.md", "b.md", "c.md"} {
		if rec := holdFile(t, g, name, "content of "+name); rec.Code != http.StatusOK {
			t.Fatalf("hold %s failed: %d", name, rec.Code)
		}
	}
	items := reviews.List(reviewstore.ReviewPending) // newest first
	if len(items) != 3 {
		t.Fatalf("pending items = %d, want 3", len(items))
	}
	root := items[len(items)-1] // the first held file roots the batch
	if root.BatchID != root.ID {
		t.Errorf("root BatchID = %q, want its own id %q", root.BatchID, root.ID)
	}
	if len(reviews.BatchMembers(root.BatchID)) != 3 {
		t.Errorf("batch members = %d, want 3", len(reviews.BatchMembers(root.BatchID)))
	}
	for _, it := range items[:len(items)-1] {
		if it.BatchID != root.ID {
			t.Errorf("sibling %s BatchID = %q, want %q", it.Title, it.BatchID, root.ID)
		}
	}

	// The console list collapses the batch into the root row and carries
	// the file inventory so the reviewer sees it is a folder. Production
	// routes the handler through withSession; mirror that here.
	console := httptest.NewRecorder()
	consoleReq := httptest.NewRequest("GET", "/sso/review/api/items", nil)
	consoleReq.AddCookie(newTestSession(t, g, "boss@corp.com"))
	g.withSession(g.handleReviewItems)(console, consoleReq)
	var list struct {
		Success bool `json:"success"`
		Data    struct {
			Items []struct {
				ID          string   `json:"id"`
				BatchCount  int      `json:"batch_count"`
				BatchTitles []string `json:"batch_titles"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(console.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode console list: %v", err)
	}
	if !list.Success || len(list.Data.Items) != 1 {
		t.Fatalf("console rows = %d, want 1 (siblings collapsed into the root)", len(list.Data.Items))
	}
	row := list.Data.Items[0]
	if row.ID != root.ID || row.BatchCount != 3 || len(row.BatchTitles) != 3 {
		t.Errorf("root row = id %s count %d titles %v, want root/3/3 names", row.ID, row.BatchCount, row.BatchTitles)
	}

	cookie := newTestSession(t, g, "boss@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+root.ID+"/approve", nil)
	httpReq.AddCookie(cookie)
	ok, msg := g.ApproveItem(g.sessionFrom(httpReq), root.ID)
	if !ok {
		t.Fatalf("approve failed: %s", msg)
	}
	if !strings.Contains(msg, "3") {
		t.Errorf("message should mention the batch size: %s", msg)
	}
	for _, it := range items {
		if got := reviews.Get(it.ID); got.Status != reviewstore.ReviewApproved {
			t.Errorf("%s status = %s, want approved (whole batch)", it.Title, got.Status)
		}
		if _, err := os.Stat(it.BodyFile); !os.IsNotExist(err) {
			t.Errorf("%s spool must be deleted after approval", it.Title)
		}
	}

	// Every member was replayed upstream.
	ingestions := 0
	for _, seen := range up.seen {
		if strings.HasSuffix(seen.Path, "/knowledge/file") {
			ingestions++
		}
	}
	if ingestions != 3 {
		t.Errorf("upstream ingestions = %d, want 3", ingestions)
	}
}

// Rejecting a batch applies to every member with the same reason.
func TestFolderUploadBatchReject(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	for _, name := range []string{"x.md", "y.md"} {
		if rec := holdFile(t, g, name, "data "+name); rec.Code != http.StatusOK {
			t.Fatalf("hold %s failed: %d", name, rec.Code)
		}
	}
	items := reviews.List(reviewstore.ReviewPending) // newest first
	if len(items) != 2 {
		t.Fatalf("pending items = %d, want 2", len(items))
	}

	// Deciding a SIBLING (not the root) must still cover the whole batch:
	// any member's decision is the folder's decision.
	cookie := newTestSession(t, g, "boss@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+items[0].ID+"/reject", nil)
	httpReq.AddCookie(cookie)
	if ok, msg := g.RejectItem(g.sessionFrom(httpReq), items[0].ID, "内容不合规"); !ok || msg != "" {
		t.Fatalf("reject failed: %q", msg)
	}
	for _, it := range items {
		got := reviews.Get(it.ID)
		if got.Status != reviewstore.ReviewRejected || got.LastError != "内容不合规" {
			t.Errorf("%s status=%s err=%q, want rejected/内容不合规", it.Title, got.Status, got.LastError)
		}
	}
}

// Files held outside the batch window stay standalone: a second folder later
// in the day is its own approval, not a sibling of the morning's.
func TestFolderUploadWindowExpiry(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	if rec := holdFile(t, g, "first.md", "one"); rec.Code != http.StatusOK {
		t.Fatalf("hold failed: %d", rec.Code)
	}
	old := batchWindow
	batchWindow = 0 // any positive age now falls outside the window
	t.Cleanup(func() { batchWindow = old })

	if rec := holdFile(t, g, "second.md", "two"); rec.Code != http.StatusOK {
		t.Fatalf("hold failed: %d", rec.Code)
	}
	items := reviews.List(reviewstore.ReviewPending)
	if len(items) != 2 {
		t.Fatalf("pending items = %d, want 2", len(items))
	}
	for _, it := range items {
		if it.BatchID != "" {
			t.Errorf("%s should be standalone, got batch %q", it.Title, it.BatchID)
		}
	}

	// Approving one must not touch the other.
	cookie := newTestSession(t, g, "boss@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+items[0].ID+"/approve", nil)
	httpReq.AddCookie(cookie)
	if ok, msg := g.ApproveItem(g.sessionFrom(httpReq), items[0].ID); !ok {
		t.Fatalf("approve failed: %s", msg)
	}
	if got := reviews.Get(items[1].ID); got.Status != reviewstore.ReviewPending {
		t.Errorf("standalone sibling status = %s, want pending", got.Status)
	}
}

// Reject deletes the spool; non-reviewers cannot decide.
func TestRejectAndPermissions(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/faq/entry",
		`{"question":"q","answer":"a"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("faq entry must be held, got %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	// A random user must not be able to decide.
	stranger := newTestSession(t, g, "mallory@corp.com")
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/reject", nil)
	httpReq.AddCookie(stranger)
	if ok, _ := g.RejectItem(g.sessionFrom(httpReq), item.ID, ""); ok {
		t.Fatal("stranger must not decide")
	}
	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewPending {
		t.Errorf("item must stay pending after denied decision, got %s", got.Status)
	}

	// The creator rejects with a reason.
	creator := newTestSession(t, g, "alice@corp.com")
	httpReq2 := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/reject", nil)
	httpReq2.AddCookie(creator)
	ok, msg := g.RejectItem(g.sessionFrom(httpReq2), item.ID, "垃圾内容")
	if !ok || msg != "" {
		t.Fatalf("creator reject failed: %s", msg)
	}
	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewRejected || got.LastError != "垃圾内容" {
		t.Errorf("reject state wrong: %+v", got)
	}
	if _, err := os.Stat(item.BodyFile); !os.IsNotExist(err) {
		t.Errorf("spool must be deleted on reject, err=%v", err)
	}
}

// Every space owner may decide — not just the KB creator. bob owns tenant 7
// but neither uploaded the file nor created the KB, so this is the pure
// multi-owner grant.
func TestSecondSpaceOwnerCanDecide(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/m.pdf","title":"多所有者"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("hold failed: %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	// bob must see the item in the review console (reviewer visibility).
	httpReq := httptest.NewRequest("GET", "/sso/review/api/items", nil)
	httpReq.AddCookie(newTestSession(t, g, "bob@corp.com"))
	rec2 := httptest.NewRecorder()
	g.withSession(g.handleReviewItems)(rec2, httpReq)
	var resp struct {
		Data struct {
			CanReview    bool `json:"can_review"`
			PendingForMe int  `json:"pending_for_me"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Data.CanReview || resp.Data.PendingForMe != 1 {
		t.Errorf("second owner payload = %+v", resp.Data)
	}

	// bob approves.
	httpReq2 := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq2.AddCookie(newTestSession(t, g, "bob@corp.com"))
	ok, msg := g.ApproveItem(g.sessionFrom(httpReq2), item.ID)
	if !ok {
		t.Fatalf("second owner approve failed: %s", msg)
	}
	if got := reviews.Get(item.ID); got.Status != reviewstore.ReviewApproved || got.DecidedBy != "web:bob@corp.com" {
		t.Errorf("state after bob approve: %+v", got)
	}
}

func TestOversizeAndMissingAuthPassThrough(t *testing.T) {
	store, _ := auth.NewStore(t.TempDir())
	signer := newTestSigner(t)
	reviews, _ := reviewstore.NewReviewStore(t.TempDir(), 1, 30) // 1MB cap
	up := newUpstreamRecorder(t)
	g := &Gateway{
		cfg: &config.Config{
			ReviewEnabled: true, ReviewMaxBodyMB: 1, ReviewAdmins: []string{"boss@corp.com"},
			Upstream: up.srv.URL,
		},
		store: store, signer: signer, review: reviews,
	}

	// Oversize → 413, nothing held.
	req := httptest.NewRequest("POST", "/api/v1/knowledge-bases/kb-1/knowledge/file",
		strings.NewReader(strings.Repeat("x", 2<<20)))
	req.Header.Set("Authorization", "Bearer t")
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	rec := httptest.NewRecorder()
	if !g.interceptReview(rec, req) {
		t.Fatal("oversize upload must be handled with 413")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("code = %d, want 413", rec.Code)
	}
	if len(reviews.List("")) != 0 {
		t.Errorf("oversize must not create items")
	}

	// No bearer → pass through untouched.
	req2 := httptest.NewRequest("POST", "/api/v1/knowledge-bases/kb-1/knowledge/url", strings.NewReader(`{}`))
	if g.interceptReview(httptest.NewRecorder(), req2) {
		t.Fatal("unauthenticated request must pass through")
	}

	// Disabled review → everything passes through.
	g.cfg.ReviewEnabled = false
	req3 := httptest.NewRequest("POST", "/api/v1/knowledge-bases/kb-1/knowledge/url", strings.NewReader(`{}`))
	req3.Header.Set("Authorization", "Bearer t")
	if g.interceptReview(httptest.NewRecorder(), req3) {
		t.Fatal("disabled review must pass through")
	}
}

// The review file endpoint streams the spooled bytes back to the reviewer.
func TestServeSpoolFile(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/file",
		"FILEBYTES", "application/pdf")
	if rec.Code != http.StatusOK {
		t.Fatalf("hold failed: %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	httpReq := httptest.NewRequest("GET", "/sso/review/api/items/"+item.ID+"/file", nil)
	rec2 := httptest.NewRecorder()
	g.serveSpool(rec2, httpReq, item, false)
	if rec2.Body.String() != "FILEBYTES" {
		t.Errorf("spool file = %q", rec2.Body.String())
	}
	if ct := rec2.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Errorf("content-type = %s", ct)
	}

	// Uploaded HTML must be downgraded so it can never execute on our origin.
	rec3 := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://x"}`, "text/html; charset=utf-8")
	item3 := reviews.List(reviewstore.ReviewPending)[0]
	_ = rec3
	rec4 := httptest.NewRecorder()
	g.serveSpool(rec4, httpReq, item3, false)
	if ct := rec4.Header().Get("Content-Type"); strings.Contains(ct, "html") {
		t.Errorf("html content-type must be neutralised, got %s", ct)
	}
}

// The full middleware path: Bearer-only request → bootstrap → handler must
// see the session (regression for the nil-context panic) and receive the
// minted cookie in the response.
func TestBearerBootstrapThroughMiddleware(t *testing.T) {
	g, _, _ := newReviewGateway(t)

	handler := g.withSession(g.handleReviewItems)
	req := httptest.NewRequest("GET", "/sso/review/api/items", nil)
	req.Header.Set("Authorization", "Bearer weknora-jwt")
	rec := httptest.NewRecorder()
	handler(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Me    map[string]string `json:"me"`
			Items []map[string]any  `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Success || resp.Data.Me["email"] != "alice@corp.com" {
		t.Errorf("unexpected payload: %s", rec.Body.String())
	}
	found := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == gwSessionCookie && c.Value != "" {
			found = true
		}
	}
	if !found {
		t.Error("bootstrap must set the session cookie")
	}

	// No credentials at all → JSON 401, never a panic.
	req2 := httptest.NewRequest("GET", "/sso/review/api/items", nil)
	rec2 := httptest.NewRecorder()
	handler(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec2.Code)
	}
}

// Re-submitting identical content while the first copy is pending must not
// queue a second item — the response mirrors the original item's synthetic id
// with an explicit already-pending message.
func TestDuplicateSubmissionsMirrored(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	body := `{"url":"https://example.com/same.pdf","title":"同一份"}`
	rec1 := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url", body, "application/json")
	if rec1.Code != http.StatusOK {
		t.Fatalf("first hold failed: %d", rec1.Code)
	}
	first := reviews.List(reviewstore.ReviewPending)
	if len(first) != 1 {
		t.Fatalf("pending = %d, want 1", len(first))
	}

	rec2 := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url", body, "application/json")
	if rec2.Code != http.StatusOK {
		t.Fatalf("duplicate hold failed: %d", rec2.Code)
	}
	var resp struct {
		Success bool   `json:"success"`
		Code    string `json:"code"`
		Message string `json:"message"`
		Data    struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(resp.Message, "已在审批中") || !strings.Contains(resp.Message, "请勿重复提交") {
		t.Errorf("duplicate message wrong: %s", resp.Message)
	}
	// The mirror points at the ORIGINAL item so the panel tracks it.
	if resp.Data.ID != "gw-review-"+first[0].ID {
		t.Errorf("mirror id = %s, want gw-review-%s", resp.Data.ID, first[0].ID)
	}
	if len(reviews.List("")) != 1 {
		t.Errorf("duplicate must not create an item")
	}

	// A different body still queues normally.
	rec3 := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/other.pdf","title":"另一份"}`, "application/json")
	if rec3.Code != http.StatusOK || len(reviews.List(reviewstore.ReviewPending)) != 2 {
		t.Errorf("distinct content must queue separately")
	}
}

// Status polls for synthetic ids are answered from the review queue; real ids
// in the same request still go to the upstream and merge into one payload.
func TestPollSynthesis(t *testing.T) {
	g, reviews, up := newReviewGateway(t)

	hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/a.pdf","title":"A"}`, "application/json")
	item := reviews.List(reviewstore.ReviewPending)[0]

	// Pending → pending.
	req := httptest.NewRequest("GET", "/api/v1/knowledge/batch?ids=gw-review-"+item.ID+"&ids=real-1&kb_id=kb-1", nil)
	req.Header.Set("Authorization", "Bearer weknora-jwt")
	rec := httptest.NewRecorder()
	if !g.handleKnowledgeBatchPoll(rec, req) {
		t.Fatal("batch poll with synthetic ids must be handled")
	}
	var resp struct {
		Success bool             `json:"success"`
		Data    []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Success || len(resp.Data) != 2 {
		t.Fatalf("rows = %+v", resp.Data)
	}
	byID := map[string]map[string]any{}
	for _, row := range resp.Data {
		byID[row["id"].(string)] = row
	}
	if byID["gw-review-"+item.ID]["parse_status"] != "pending" {
		t.Errorf("pending row = %+v", byID["gw-review-"+item.ID])
	}
	if byID["real-1"] == nil {
		t.Errorf("real id must be forwarded upstream: %+v", byID)
	}

	// Reject → cancelled with reason; unknown id → deleted.
	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/reject", nil)
	httpReq.AddCookie(newTestSession(t, g, "alice@corp.com"))
	if ok, msg := g.RejectItem(g.sessionFrom(httpReq), item.ID, "不合格"); !ok {
		t.Fatalf("reject failed: %s", msg)
	}
	req2 := httptest.NewRequest("GET", "/api/v1/knowledge/batch?ids=gw-review-"+item.ID+"&ids=gw-review-unknown", nil)
	rec2 := httptest.NewRecorder()
	g.handleKnowledgeBatchPoll(rec2, req2)
	var resp2 struct {
		Data []map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	byID2 := map[string]map[string]any{}
	for _, row := range resp2.Data {
		byID2[row["id"].(string)] = row
	}
	if byID2["gw-review-"+item.ID]["parse_status"] != "cancelled" {
		t.Errorf("rejected row = %+v", byID2["gw-review-"+item.ID])
	}
	if byID2["gw-review-unknown"]["parse_status"] != "deleted" {
		t.Errorf("unknown row = %+v", byID2["gw-review-unknown"])
	}
	_ = up
}

// The items payload exposes what the sidebar menu needs: can_review,
// pending_for_me and the caller's own submission list.
func TestItemsPayloadFields(t *testing.T) {
	g, _, _ := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/x.pdf","title":"X"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("hold failed: %d", rec.Code)
	}

	// The creator's session: can_review with one pending decision.
	httpReq := httptest.NewRequest("GET", "/sso/review/api/items", nil)
	httpReq.AddCookie(newTestSession(t, g, "alice@corp.com"))
	rec2 := httptest.NewRecorder()
	g.withSession(g.handleReviewItems)(rec2, httpReq)
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			CanReview    bool             `json:"can_review"`
			PendingForMe int              `json:"pending_for_me"`
			Items        []map[string]any `json:"items"`
			Mine         []map[string]any `json:"mine"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Success || !resp.Data.CanReview || resp.Data.PendingForMe != 1 {
		t.Errorf("reviewer payload = %+v", resp.Data)
	}
	// alice is both uploader and reviewer here → mine carries the item too.
	if len(resp.Data.Mine) != 1 {
		t.Errorf("mine = %d, want 1", len(resp.Data.Mine))
	}

	// A stranger sees neither the review entry nor a can_review flag
	// (the reviewer-null fallback stays visible but undecidable, and this
	// item HAS a reviewer).
	httpReq2 := httptest.NewRequest("GET", "/sso/review/api/items", nil)
	httpReq2.AddCookie(newTestSession(t, g, "mallory@corp.com"))
	rec3 := httptest.NewRecorder()
	g.withSession(g.handleReviewItems)(rec3, httpReq2)
	var resp3 struct {
		Data struct {
			CanReview    bool             `json:"can_review"`
			PendingForMe int              `json:"pending_for_me"`
			Items        []map[string]any `json:"items"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec3.Body.Bytes(), &resp3)
	if resp3.Data.CanReview || resp3.Data.PendingForMe != 0 || len(resp3.Data.Items) != 0 {
		t.Errorf("stranger payload = %+v", resp3.Data)
	}
}

// The DingTalk one-tap flow: signed URL → confirm page → POST decision.
// Also covers tampered/expired tokens and the already-decided idempotency.
func TestOneTapApprovalFlow(t *testing.T) {
	g, reviews, up := newReviewGateway(t)
	g.cfg.PublicBaseURL = "http://192.168.23.128:8080"
	g.cfg.ReviewTokenTTL = 7 * 24 * time.Hour

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/tap.pdf","title":"一键审批"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("hold failed: %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	// Valid link → confirmation page with the item details.
	pageURL := g.approveURL(item, "approve", "alice@corp.com")
	req := httptest.NewRequest("GET", pageURL, nil)
	rec2 := httptest.NewRecorder()
	g.handleApprovePage(rec2, req)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "确认通过") || !strings.Contains(rec2.Body.String(), "一键审批") {
		t.Fatalf("confirm page wrong: %d %s", rec2.Code, dingtalk.Truncate(rec2.Body.String(), 200))
	}

	// Tampered signature → rejected.
	tampered := strings.Replace(pageURL, "sig=", "sig=x", 1)
	rec3 := httptest.NewRecorder()
	g.handleApprovePage(rec3, httptest.NewRequest("GET", tampered, nil))
	if !strings.Contains(rec3.Body.String(), "链接无效") {
		t.Errorf("tampered token must be rejected, got %s", dingtalk.Truncate(rec3.Body.String(), 120))
	}

	// Expired token → rejected.
	expiredExp := time.Now().Add(-time.Hour).Unix()
	expired := g.cfg.PublicBaseURL + fmt.Sprintf("/sso/approve?item=%s&act=approve&exp=%d&sig=%s&by=%s",
		item.ID, expiredExp, g.actionTokenSig(item.ID, "approve", expiredExp, "alice@corp.com"), "alice@corp.com")
	rec4 := httptest.NewRecorder()
	g.handleApprovePage(rec4, httptest.NewRequest("GET", expired, nil))
	if !strings.Contains(rec4.Body.String(), "链接无效") {
		t.Errorf("expired token must be rejected, got %s", dingtalk.Truncate(rec4.Body.String(), 120))
	}

	// POST confirm → decision executed with dingtalk actor, doc replayed.
	confirm := strings.Replace(pageURL, "/sso/approve?", "/sso/approve/confirm?", 1)
	post := httptest.NewRequest("POST", confirm, nil)
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec5 := httptest.NewRecorder()
	g.handleApproveConfirm(rec5, post)
	if !strings.Contains(rec5.Body.String(), "已通过审批") {
		t.Errorf("result page wrong: %s", dingtalk.Truncate(rec5.Body.String(), 160))
	}

	got := reviews.Get(item.ID)
	if got.Status != reviewstore.ReviewApproved {
		t.Errorf("status = %s, want approved", got.Status)
	}
	if !strings.HasPrefix(got.DecidedBy, "dingtalk:") {
		t.Errorf("decided_by = %q, want dingtalk actor", got.DecidedBy)
	}
	replay := up.last()
	if !strings.HasSuffix(replay.Path, "/knowledge/url") {
		t.Errorf("replay path = %s", replay.Path)
	}

	// Replaying the same link shows the final state instead of re-deciding.
	rec6 := httptest.NewRecorder()
	g.handleApprovePage(rec6, httptest.NewRequest("GET", pageURL, nil))
	if !strings.Contains(rec6.Body.String(), "已通过审批") {
		t.Errorf("decided page wrong: %s", dingtalk.Truncate(rec6.Body.String(), 120))
	}
}

// The reject token path records the reason and notifies via the shared core.
func TestOneTapRejectFlow(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/r.pdf","title":"拒绝链路"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("hold failed: %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	pageURL := g.approveURL(item, "reject", "bob@corp.com")
	form := strings.TrimPrefix(pageURL, g.cfg.PublicBaseURL+"/sso/approve?") + "&reason=内容不符"
	post := httptest.NewRequest("POST", "/sso/approve/confirm?"+form, nil)
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec2 := httptest.NewRecorder()
	g.handleApproveConfirm(rec2, post)

	if !strings.Contains(rec2.Body.String(), "未通过审批") {
		t.Errorf("result page wrong: %s", dingtalk.Truncate(rec2.Body.String(), 160))
	}
	got := reviews.Get(item.ID)
	if got.Status != reviewstore.ReviewRejected || got.LastError != "内容不符" {
		t.Errorf("reject state wrong: %+v", got)
	}
	if !strings.HasPrefix(got.DecidedBy, "dingtalk:") {
		t.Errorf("decided_by = %q", got.DecidedBy)
	}
}

// The card's 查看审批文件 link (act=view) streams the original file inline
// while pending, and shows the decided-state page afterwards.
func TestViewFileLink(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)

	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/file",
		"VIEWFILEBYTES", "application/pdf")
	if rec.Code != http.StatusOK {
		t.Fatalf("hold failed: %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]

	// Pending → file bytes inline.
	viewURL := g.approveURL(item, "view", "alice@corp.com")
	req := httptest.NewRequest("GET", viewURL, nil)
	rec2 := httptest.NewRecorder()
	g.handleApprovePage(rec2, req)
	if rec2.Body.String() != "VIEWFILEBYTES" {
		t.Errorf("view page = %q, want file bytes", dingtalk.Truncate(rec2.Body.String(), 120))
	}
	if cd := rec2.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") {
		t.Errorf("disposition = %q, want inline", cd)
	}
	if ct := rec2.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Errorf("content-type = %q", ct)
	}

	// Decided → state page, no dead download.
	httpReq := httptest.NewRequest("POST", "/sso/approve/api/items/"+item.ID+"/approve", nil)
	httpReq.AddCookie(newTestSession(t, g, "alice@corp.com"))
	if ok, msg := g.ApproveItem(g.sessionFrom(httpReq), item.ID); !ok {
		t.Fatalf("approve failed: %s", msg)
	}
	rec3 := httptest.NewRecorder()
	g.handleApprovePage(rec3, httptest.NewRequest("GET", viewURL, nil))
	if !strings.Contains(rec3.Body.String(), "已通过审批") {
		t.Errorf("decided view page wrong: %s", dingtalk.Truncate(rec3.Body.String(), 120))
	}
}

// The 24h access-token deadline: when a replay hits 401 the gateway exchanges
// the captured refresh token for a fresh access token and retries, so late
// approvals still ingest instead of expiring.
func TestReplayRefreshSurvivesExpiredToken(t *testing.T) {
	g, reviews, _ := newReviewGateway(t)
	g.cfg.ReviewReplayRefresh = true

	// Upstream: ingestion 401s on the captured (stale) bearer, 200s on the
	// refreshed one; /auth/refresh rotates the pair.
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.URL.Path == "/api/v1/auth/refresh":
			var payload struct {
				RefreshToken string `json:"refreshToken"`
			}
			_ = json.Unmarshal(body, &payload)
			if payload.RefreshToken != "stored-refresh" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeJSON(w, 200, map[string]any{
				"success": true, "access_token": "fresh-token", "refresh_token": "fresh-refresh",
			})
		case strings.HasPrefix(r.URL.Path, "/api/v1/knowledge"):
			if r.Header.Get("Authorization") != "Bearer fresh-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{}})
		default:
			writeJSON(w, 200, map[string]any{"success": true, "data": map[string]any{}})
		}
	}))
	defer stub.Close()
	origUp := g.cfg.Upstream
	t.Cleanup(func() { g.cfg.Upstream = origUp })

	creds, err := creds.NewCredStore(t.TempDir(), stub.URL)
	if err != nil {
		t.Fatalf("cred store: %v", err)
	}
	creds.Observe("alice@corp.com", "old-access", "stored-refresh")
	g.creds = creds

	// Hold against the real metadata upstream first, then point the gateway
	// at the auth-failing stub for the replay leg.
	rec := hold(t, g, "POST", "/api/v1/knowledge-bases/kb-1/knowledge/url",
		`{"url":"https://example.com/late.pdf","title":"迟到审批"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("hold failed: %d", rec.Code)
	}
	item := reviews.List(reviewstore.ReviewPending)[0]
	g.cfg.Upstream = stub.URL

	httpReq := httptest.NewRequest("POST", "/sso/review/api/items/"+item.ID+"/approve", nil)
	httpReq.AddCookie(newTestSession(t, g, "alice@corp.com"))
	ok, msg := g.ApproveItem(g.sessionFrom(httpReq), item.ID)
	if !ok {
		t.Fatalf("late approve failed: %s", msg)
	}

	got := reviews.Get(item.ID)
	if got.Status != reviewstore.ReviewApproved {
		t.Errorf("status = %s, want approved via refresh", got.Status)
	}
	if got.AuthHeader != "Bearer fresh-token" {
		t.Errorf("stored auth header = %q, want refreshed bearer", got.AuthHeader)
	}
	if creds.RefreshEmailFor("fresh-refresh") != "alice@corp.com" {
		t.Errorf("rotated refresh token not recorded (RefreshEmailFor mismatch)")
	}
}

// Passive capture: the OIDC callback fragment, login bodies and refresh
// responses all land in the cred store with the right owner.
func TestCaptureAuthTraffic(t *testing.T) {
	g, _, _ := newReviewGateway(t)
	creds, err := creds.NewCredStore(t.TempDir(), g.cfg.Upstream)
	if err != nil {
		t.Fatalf("cred store: %v", err)
	}
	creds.Observe("alice@corp.com", "a1", "stored-refresh")
	g.creds = creds

	// OIDC callback: tokens ride in the redirect fragment.
	payload, _ := json.Marshal(map[string]any{
		"success": true,
		"user":    map[string]any{"email": "bob@corp.com"},
		"token":   "bob-access", "refresh_token": "bob-refresh",
	})
	frag := url.QueryEscape(base64.RawURLEncoding.EncodeToString(payload))
	resp := &http.Response{
		StatusCode: http.StatusFound,
		Header:     http.Header{"Location": {"http://front/#oidc_result=" + frag}},
		Request:    httptest.NewRequest("GET", "/api/v1/auth/oidc/callback", nil),
	}
	g.captureAuthResponse(resp)
	bob := creds.LookupByEmail("bob@corp.com")
	if bob == nil || bob.Access != "bob-access" || bob.Refresh != "bob-refresh" {
		t.Errorf("oidc capture = %+v", bob)
	}

	// Login body: flat JSON with user + token pair.
	resp2 := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"success":true,"user":{"email":"carol@corp.com"},"token":"c1","refresh_token":"c2"}`)),
		Request:    httptest.NewRequest("POST", "/api/v1/auth/login", nil),
	}
	g.captureAuthResponse(resp2)
	carol := creds.LookupByEmail("carol@corp.com")
	if carol == nil || carol.Refresh != "c2" {
		t.Errorf("login capture = %+v", carol)
	}
	// The drained body must still serve the exact bytes.
	after, _ := io.ReadAll(resp2.Body)
	if string(after) != `{"success":true,"user":{"email":"carol@corp.com"},"token":"c1","refresh_token":"c2"}` {
		t.Errorf("drained body altered: %q", after)
	}

	// Refresh response: attributed via the old refresh token stashed in the
	// request context.
	req := httptest.NewRequest("POST", "/api/v1/auth/refresh", strings.NewReader(`{"refreshToken":"stored-refresh"}`))
	req = stashRefreshRequestBody(req)
	resp3 := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"access_token":"a2","refresh_token":"r2"}`)),
		Request:    req,
	}
	g.captureAuthResponse(resp3)
	alice := creds.LookupByEmail("alice@corp.com")
	if alice == nil || alice.Access != "a2" || alice.Refresh != "r2" {
		t.Errorf("refresh capture = %+v", alice)
	}
	if creds.RefreshEmailFor("r2") != "alice@corp.com" {
		t.Errorf("rotation attribution broken: RefreshEmailFor mismatch")
	}
}
