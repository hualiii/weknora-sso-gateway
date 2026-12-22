package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"weknora-sso-gateway/internal/auth"
	"weknora-sso-gateway/internal/dingtalk"
	"weknora-sso-gateway/internal/reviewstore"
)

// ingestionMatch describes a request the review feature holds back.
type ingestionMatch struct {
	KBID string
	Kind string // file | url | manual | manual-update | faq | wiki
}

// shouldIntercept matches the WeKnora ingestion routes the gateway must hold.
// Mirrors internal/router/routes_knowledge.go:
//
//	POST /api/v1/knowledge-bases/{id}/knowledge/file|url|manual
//	POST /api/v1/knowledge-bases/{id}/faq/entry|entries
//	POST /api/v1/knowledgebase/{kb_id}/wiki/pages        (note: knowledgebase, not knowledge-bases)
//	PUT  /api/v1/knowledge-bases/{id}/knowledge/manual/{kid}  (+ legacy /api/v1/knowledge/manual/{kid})
//
// Deliberately NOT matched: reparse/batch-reparse (retry of already ingested
// documents), FAQ entry edits (PUT/PATCH of existing content), deletes, moves.
func shouldIntercept(method, rawPath string) *ingestionMatch {
	seg := strings.Split(strings.Trim(rawPath, "/"), "/")
	// 0    1    2                3            4        5
	// api  v1   knowledge-bases  {id}         knowledge  file|url|manual
	// api  v1   knowledge-bases  {id}         faq        entry|entries
	// api  v1   knowledgebase    {kb_id}      wiki       pages
	// api  v1   knowledge        manual       {kid}      (legacy update)
	if len(seg) < 5 || seg[0] != "api" || seg[1] != "v1" {
		return nil
	}

	switch {
	case seg[2] == "knowledge-bases" && seg[4] == "knowledge" && len(seg) >= 6:
		switch {
		case method == http.MethodPost && seg[5] == "file" && len(seg) == 6:
			return &ingestionMatch{KBID: seg[3], Kind: "file"}
		case method == http.MethodPost && seg[5] == "url" && len(seg) == 6:
			return &ingestionMatch{KBID: seg[3], Kind: "url"}
		case method == http.MethodPost && seg[5] == "manual" && len(seg) == 6:
			return &ingestionMatch{KBID: seg[3], Kind: "manual"}
		case method == http.MethodPut && seg[5] == "manual" && len(seg) == 7:
			// The publish transition (…/knowledge/manual/{kid}); the body
			// check (status=publish) happens after spooling.
			return &ingestionMatch{KBID: seg[3], Kind: "manual-update"}
		}
	case seg[2] == "knowledge-bases" && seg[4] == "faq" && len(seg) == 6:
		if method == http.MethodPost && (seg[5] == "entry" || seg[5] == "entries") {
			return &ingestionMatch{KBID: seg[3], Kind: "faq"}
		}
	case seg[2] == "knowledgebase" && seg[4] == "wiki" && len(seg) == 6:
		if method == http.MethodPost && seg[5] == "pages" {
			return &ingestionMatch{KBID: seg[3], Kind: "wiki"}
		}
	case seg[2] == "knowledge" && seg[3] == "manual" && len(seg) == 5:
		// Legacy alias PUT /api/v1/knowledge/manual/{kid}.
		if method == http.MethodPut {
			return &ingestionMatch{Kind: "manual-update"}
		}
	}
	return nil
}

// interceptReview is the proxy-side hook. It returns true when the request was
// handled (held for review, or rejected outright) and false when it should
// flow to the upstream unchanged.
func (g *Gateway) interceptReview(w http.ResponseWriter, r *http.Request) bool {
	if g.cfg == nil || !g.cfg.ReviewEnabled || g.review == nil {
		return false
	}
	match := shouldIntercept(r.Method, r.URL.Path)
	if match == nil {
		return false
	}

	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		// No credentials to replay later; let the upstream answer natively.
		return false
	}

	// Spool first: every decision below needs the bytes, and pass-through
	// cases get them back via the restore hook.
	finalize, restore, spoolPath, overLimit, err := g.review.SpoolBody(r)
	if err != nil {
		log.Printf("review: spool failed for %s: %v", r.URL.Path, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "message": "审核暂存失败，请稍后重试",
		})
		return true
	}
	if overLimit {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
			"success": false,
			"message": fmt.Sprintf("文件超过审核上限 %dMB，请压缩后上传或联系管理员", g.cfg.ReviewMaxBodyMB),
		})
		return true
	}
	r.Body = http.NoBody // consumed by the spool; restore() overrides it

	// Manual knowledge only needs review when it publishes (drafts are not
	// parsed and never enter the index). Restore the body and pass through.
	if match.Kind == "manual" || match.Kind == "manual-update" {
		if !spoolSaysPublish(spoolPath) {
			restore()
			return false
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	status, uploader := g.fetchUploader(ctx, auth)
	if status == http.StatusUnauthorized {
		// The bearer is already dead — pass through so WeKnora answers with
		// its native 401 instead of us parking an unreplayable item.
		restore()
		return false
	}

	// Legacy manual updates only name a knowledge id; walk it back to the KB.
	kbID := match.KBID
	var knowledgeTitle string
	if kbID == "" {
		kbID, knowledgeTitle = g.resolveKBFromKnowledge(ctx, auth, knowledgeIDFromPath(r.URL.Path))
	}

	kb := g.fetchKB(ctx, auth, r.Header.Get("X-Tenant-ID"), kbID)
	reviewerEmails, reviewerNames := g.resolveReviewers(ctx, auth, kb)

	bodyFile, bodySize, err := finalize()
	if err != nil {
		log.Printf("review: finalize failed for %s: %v", r.URL.Path, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "message": "审核暂存失败，请稍后重试",
		})
		return true
	}

	// Title extraction reads the finalized spool (the temp path was renamed
	// away by finalize).
	title := extractTitle(match.Kind, bodyFile, r.Header.Get("Content-Type"))
	title = firstNonEmpty(title, knowledgeTitle)
	contentHash := hashContent(match.Kind, bodyFile, r.Header.Get("Content-Type"))

	// Duplicate guard: identical content already pending in this KB mirrors
	// the original instead of queueing again.
	if dup := g.review.FindPendingDuplicate(kbID, contentHash); dup != nil {
		_ = os.Remove(bodyFile)
		log.Printf("review: duplicate of %s blocked (kb=%s uploader=%s)", dup.ID, kbID, uploader.Email)
		writeHoldResponse(w, holdResponse{
			ItemID:  dup.ID,
			Status:  "pending",
			Message: fmt.Sprintf("《%s》已在审批中，请勿重复提交，等待审核结果即可", title),
		})
		return true
	}

	item := &reviewstore.ReviewItem{
		KBID:           kbID,
		KBName:         kb.Name,
		KBType:         kb.Type,
		Method:         r.Method,
		Path:           r.URL.Path,
		Query:          r.URL.RawQuery,
		ContentType:    r.Header.Get("Content-Type"),
		AuthHeader:     auth,
		// Replay must mirror the original request. The SPA never sends
		// X-Tenant-ID — it relies on the JWT tenant claim plus WeKnora's
		// shared-KB grant path (kb_shares). Falling back to kb.TenantID
		// here would fabricate a workspace switch the browser never made:
		// WeKnora's resolveTargetTenant then demands an active membership
		// row in the KB's workspace and 403s shared-space uploaders, whose
		// access is an organization-level share rather than a membership.
		TenantID:       strings.TrimSpace(r.Header.Get("X-Tenant-ID")),
		BodyFile:       bodyFile,
		BodySize:       bodySize,
		Title:          title,
		ContentHash:    contentHash,
		UploaderID:     uploader.ID,
		UploaderEmail:  uploader.Email,
		UploaderName:   uploader.Name,
		ReviewerEmails: reviewerEmails,
		ReviewerNames:  reviewerNames,
	}

	// Folder uploads arrive as a burst of file POSTs; link this one to the
	// batch rooted at the first held file so one decision covers the whole
	// folder instead of one approval card per file.
	if match.Kind == "file" {
		if parent := g.review.FindJoinableBatch(uploader.ID, kbID, r.Method, r.URL.Path, batchWindow); parent != nil {
			batchID := parent.BatchID
			if batchID == "" {
				batchID = parent.ID
				g.review.SetBatchID(parent.ID, batchID)
			}
			item.BatchID = batchID
		}
	}

	if err := g.review.Create(item); err != nil {
		_ = os.Remove(bodyFile)
		log.Printf("review: persist failed for %s: %v", r.URL.Path, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false, "message": "审核登记失败，请稍后重试",
		})
		return true
	}

	log.Printf("review: held %s %s kb=%s uploader=%s reviewers=%v size=%d id=%s batch=%s",
		r.Method, r.URL.Path, kbID, uploader.Email, reviewerEmails, bodySize, item.ID, item.BatchID)

	// Push the approval card to the reviewer and (optionally) a group mirror.
	// Both are best-effort and never block or fail the hold itself. Batched
	// folder uploads send ONE aggregated card instead of one per file.
	g.notifyHold(item)

	reviewer := reviewerLabel(item)
	writeHoldResponse(w, holdResponse{
		ItemID:  item.ID,
		Status:  "pending",
		Message: fmt.Sprintf("已提交审批：《%s》 待知识库%s空间所有者%s审核，通过后自动入库", title, kbLabel(item), reviewer),
	})
	return true
}

// batchWindow is how long after a held file upload a sibling file from the
// same uploader and KB counts as part of the same folder upload. The SPA
// fires folder files in a near-simultaneous burst (26 files in half a
// second in the wild), so a few seconds is generous. Vars so tests can
// shrink them.
var (
	batchWindow   = 3 * time.Second
	holdCardDelay = 4 * time.Second // root's card waits for the window to close
)

// notifyHold pushes the reviewer card and the optional group mirror for a
// held item. Standalone holds push immediately. Batch roots (folder uploads)
// wait one window so their siblings land first, then a single aggregated
// card goes out — one folder, one approval card. Siblings push nothing:
// the root's card covers them.
func (g *Gateway) notifyHold(item *reviewstore.ReviewItem) {
	if item.BatchID == "" {
		g.notifyReviewerCard(item, nil)
		g.broadcastHold(item, nil)
		return
	}
	if item.ID != item.BatchID {
		return
	}
	go func() {
		time.Sleep(holdCardDelay)
		root := g.review.Get(item.ID)
		if root == nil || root.Status != reviewstore.ReviewPending {
			return // decided (or purged) before the card fired
		}
		members := g.review.BatchMembers(root.BatchID)
		g.notifyReviewerCard(root, members)
		g.broadcastHold(root, members)
	}()
}

// holdResponse is the body for a held ingestion. It is deliberately shaped
// like a successful WeKnora upload (HTTP 200, success:true, data.id) so the
// SPA's upload panel treats it as a normal completed transfer instead of an
// error — the panel then tracks the synthetic knowledge id through the
// gateway's /knowledge/batch polling hook. `code` marks it for the injected
// toast, which announces 已提交审批.
type holdResponse struct {
	ItemID  string
	Status  string
	Message string
}

func writeHoldResponse(w http.ResponseWriter, h holdResponse) {
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"code":    "PENDING_REVIEW",
		"message": h.Message,
		"data": map[string]any{
			"id":           "gw-review-" + h.ItemID,
			"parse_status": h.Status,
		},
	})
}

// gwReviewIDPrefix marks the synthetic knowledge ids the gateway hands out
// for held uploads. The SPA polls /api/v1/knowledge/batch with them; the
// gateway answers with a status row that drives the upload panel.
const gwReviewIDPrefix = "gw-review-"

// syntheticPollRow maps a held item's state onto the panel's parse_status
// vocabulary: pending keeps the row "parsing" (a calm spinner), approval
// finishes it green, rejection/expiry surfaces why in error_message.
func (g *Gateway) syntheticPollRow(item *reviewstore.ReviewItem) map[string]any {
	row := map[string]any{
		"id":           gwReviewIDPrefix + item.ID,
		"file_name":    item.Title,
		"parse_status": "pending",
	}
	switch item.Status {
	case reviewstore.ReviewApproved:
		row["parse_status"] = "completed"
	case reviewstore.ReviewRejected:
		row["parse_status"] = "cancelled"
		row["error_message"] = "审核未通过：" + item.LastError
	case reviewstore.ReviewExpired:
		row["parse_status"] = "failed"
		row["error_message"] = "等待审批超时（登录凭证失效），请重新上传"
	}
	return row
}

// handleKnowledgeBatchPoll intercepts GET /api/v1/knowledge/batch when the
// requested ids include the gateway's synthetic gw-review-* ids. Real ids are
// answered by the upstream as usual; synthetic ones get status rows from the
// review queue so the upload panel tracks held uploads without errors.
// Returns false when the request carries no synthetic ids (normal proxying).
func (g *Gateway) handleKnowledgeBatchPoll(w http.ResponseWriter, r *http.Request) bool {
	if g.cfg == nil || !g.cfg.ReviewEnabled || g.review == nil {
		return false
	}
	if r.URL.Path != "/api/v1/knowledge/batch" {
		return false
	}
	ids := r.URL.Query()["ids"]
	var gwIDs, realIDs []string
	for _, id := range ids {
		if strings.HasPrefix(id, gwReviewIDPrefix) {
			gwIDs = append(gwIDs, strings.TrimPrefix(id, gwReviewIDPrefix))
		} else {
			realIDs = append(realIDs, id)
		}
	}
	if len(gwIDs) == 0 {
		return false
	}

	rows := make([]map[string]any, 0, len(ids))
	if len(realIDs) > 0 {
		if upstreamRows := g.forwardKnowledgeBatch(r, realIDs); upstreamRows != nil {
			rows = append(rows, upstreamRows...)
		}
	}
	for _, id := range gwIDs {
		item := g.review.Get(id)
		if item == nil {
			rows = append(rows, map[string]any{"id": gwReviewIDPrefix + id, "parse_status": "deleted"})
			continue
		}
		rows = append(rows, g.syntheticPollRow(item))
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": rows})
	return true
}

// forwardKnowledgeBatch proxies a batch query for real ids to the upstream.
// Returns nil on any failure — the panel tolerates a missing chunk.
func (g *Gateway) forwardKnowledgeBatch(r *http.Request, realIDs []string) []map[string]any {
	q := r.URL.Query()
	q["ids"] = realIDs
	target := strings.TrimRight(g.cfg.Upstream, "/") + "/api/v1/knowledge/batch?" + q.Encode()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		return nil
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if tenant := r.Header.Get("X-Tenant-ID"); tenant != "" {
		req.Header.Set("X-Tenant-ID", tenant)
	}
	resp, err := upstreamClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	var out struct {
		Success bool             `json:"success"`
		Data    []map[string]any `json:"data"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out.Data
}

// hashContent fingerprints the payload for duplicate detection: the file
// part's bytes for uploads, the raw body for JSON ingestion.
func hashContent(kind, bodyFile, contentType string) string {
	h := sha256.New()
	if kind == "file" {
		if f, err := os.Open(bodyFile); err == nil {
			defer f.Close()
			if part := firstFilePart(f, contentType); part != nil {
				defer part.Close()
				_, _ = io.Copy(h, part)
				return hex.EncodeToString(h.Sum(nil))
			}
		}
	}
	raw, err := os.ReadFile(bodyFile)
	if err != nil {
		return ""
	}
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

// firstFilePart streams to the first multipart part carrying a filename.
func firstFilePart(f *os.File, contentType string) *multipart.Part {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["boundary"] == "" {
		return nil
	}
	reader := multipart.NewReader(f, params["boundary"])
	for {
		part, err := reader.NextPart()
		if err != nil {
			return nil
		}
		if part.FileName() != "" {
			return part
		}
		part.Close()
	}
}

func displayTitle(item *reviewstore.ReviewItem) string {
	if item.Title != "" {
		return fmt.Sprintf("《%s》", item.Title)
	}
	return "上传内容"
}

func kbLabel(item *reviewstore.ReviewItem) string {
	if item.KBName != "" {
		return fmt.Sprintf("「%s」", item.KBName)
	}
	return ""
}

// reviewerLabel renders the resolved space owners for display. Long lists
// collapse to the first two names plus a count.
func reviewerLabel(item *reviewstore.ReviewItem) string {
	names := make([]string, 0, len(item.ReviewerNames))
	for _, n := range item.ReviewerNames {
		if strings.TrimSpace(n) != "" {
			names = append(names, strings.TrimSpace(n))
		}
	}
	if len(names) == 0 {
		for _, e := range item.ReviewerEmails {
			if strings.TrimSpace(e) != "" {
				names = append(names, strings.TrimSpace(e))
			}
		}
	}
	switch {
	case len(names) == 0:
		return "管理员"
	case len(names) <= 3:
		return fmt.Sprintf("「%s」", strings.Join(names, "、"))
	default:
		return fmt.Sprintf("「%s、%s 等%d人」", names[0], names[1], len(names))
	}
}

// spoolSaysPublish reads status out of a spooled manual-knowledge JSON body.
// Draft content never parses, so drafts pass through unintercepted.
func spoolSaysPublish(spoolPath string) bool {
	f, err := os.Open(spoolPath)
	if err != nil {
		return false
	}
	defer f.Close()
	var payload struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(f).Decode(&payload); err != nil {
		return false
	}
	return strings.EqualFold(payload.Status, "publish")
}

// knowledgeIDFromPath extracts {kid} from .../knowledge/manual/{kid}.
func knowledgeIDFromPath(rawPath string) string {
	seg := strings.Split(strings.Trim(rawPath, "/"), "/")
	return seg[len(seg)-1]
}

// resolveKBFromKnowledge walks a knowledge id back to its KB (legacy update
// paths carry no KB in the URL).
func (g *Gateway) resolveKBFromKnowledge(ctx context.Context, auth, kid string) (string, string) {
	var out struct {
		Success bool `json:"success"`
		Data    struct {
			KnowledgeBaseID string `json:"knowledge_base_id"`
			Title           string `json:"title"`
			FileName        string `json:"file_name"`
		} `json:"data"`
	}
	if status, ok := g.upstreamGet(ctx, auth, "", "/api/v1/knowledge/"+kid, &out); !ok || status != http.StatusOK || !out.Success {
		return "", ""
	}
	return out.Data.KnowledgeBaseID, firstNonEmpty(out.Data.Title, out.Data.FileName)
}

// ---- upstream metadata ----

type uploaderInfo struct {
	ID    string
	Email string
	Name  string
}

type kbInfo struct {
	Name     string
	Type     string
	TenantID string
	Creator  string
}

// fetchUploader asks WeKnora who the caller is. WeKnora validates its own
// JWT; the gateway never needs JWT_SECRET. The user lives under data.user
// (data also carries tenant/memberships). No tenant header is sent: /auth/me
// is identity-level.
func (g *Gateway) fetchUploader(ctx context.Context, auth string) (int, uploaderInfo) {
	var out struct {
		Success bool `json:"success"`
		Data    struct {
			ID       string `json:"id"`
			Email    string `json:"email"`
			Username string `json:"username"`
			Nickname string `json:"nickname"`
			User     struct {
				ID       string `json:"id"`
				Email    string `json:"email"`
				Username string `json:"username"`
				Nickname string `json:"nickname"`
			} `json:"user"`
		} `json:"data"`
	}
	status, ok := g.upstreamGet(ctx, auth, "", "/api/v1/auth/me", &out)
	if !ok || !out.Success {
		return status, uploaderInfo{}
	}
	id := firstNonEmpty(out.Data.User.ID, out.Data.ID)
	email := strings.ToLower(firstNonEmpty(out.Data.User.Email, out.Data.Email))
	name := firstNonEmpty(out.Data.User.Username, out.Data.User.Nickname, out.Data.Username, out.Data.Nickname, email)
	return status, uploaderInfo{ID: id, Email: email, Name: name}
}

func (g *Gateway) fetchKB(ctx context.Context, auth, tenantID, kbID string) kbInfo {
	info := kbInfo{TenantID: tenantID}
	if kbID == "" {
		return info
	}
	var out struct {
		Success bool `json:"success"`
		Data    struct {
			Name      string `json:"name"`
			Type      string `json:"type"`
			TenantID  uint64 `json:"tenant_id"`
			CreatorID string `json:"creator_id"`
		} `json:"data"`
	}
	// The tenant header matters: WeKnora resolves the caller's role from it
	// (falling back to the JWT claim), and a caller browsing workspace B
	// cannot read workspace A's KB without it.
	if status, ok := g.upstreamGet(ctx, auth, tenantID, "/api/v1/knowledge-bases/"+kbID, &out); !ok || status != http.StatusOK || !out.Success {
		log.Printf("review: kb detail %s failed (status %d)", kbID, status)
		return info
	}
	info.Name = out.Data.Name
	info.Type = out.Data.Type
	info.Creator = out.Data.CreatorID
	if info.TenantID == "" {
		info.TenantID = fmt.Sprintf("%d", out.Data.TenantID)
	}
	return info
}

// resolveReviewers maps the space (tenant) owners to emails the gateway can
// match against its session cookies (WeKnora emails are exactly the
// identities this gateway issued). A space may have several owners — all of
// them may decide.
//
// The lookup runs under the uploader's credentials first, but a shared-space
// uploader has no membership row in the KB's workspace and WeKnora 403s
// their tenant member list. When that happens the lookup retries under every
// other captured identity (freshest first — the space owner uses WeKnora
// through this gateway, so a live token for them is on file). If owners
// still cannot be resolved, REVIEW_ADMINS become the reviewers so the
// DingTalk approval card always goes out (admins may decide anyway).
func (g *Gateway) resolveReviewers(ctx context.Context, auth string, kb kbInfo) ([]string, []string) {
	if kb.TenantID == "" {
		return g.adminReviewers()
	}
	if emails, names := g.lookupSpaceOwners(ctx, auth, kb.TenantID); len(emails) > 0 {
		return emails, names
	}
	if g.creds != nil {
		for _, t := range g.creds.Snapshot() {
			if emails, names := g.lookupSpaceOwners(ctx, "Bearer "+t.Access, kb.TenantID); len(emails) > 0 {
				log.Printf("review: resolved tenant %s owners via a captured credential", kb.TenantID)
				return emails, names
			}
		}
	}
	log.Printf("review: no owner resolvable for tenant %s, reviewers fall back to admins", kb.TenantID)
	return g.adminReviewers()
}

// adminReviewers renders REVIEW_ADMINS as the reviewer list.
func (g *Gateway) adminReviewers() ([]string, []string) {
	emails := make([]string, 0, len(g.cfg.ReviewAdmins))
	for _, a := range g.cfg.ReviewAdmins {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			emails = append(emails, a)
		}
	}
	return emails, nil
}

// lookupSpaceOwners walks the tenant member pages collecting every owner.
func (g *Gateway) lookupSpaceOwners(ctx context.Context, auth, tenantID string) ([]string, []string) {
	var out struct {
		Success bool `json:"success"`
		Data    struct {
			Members []struct {
				UserID   string `json:"user_id"`
				Email    string `json:"email"`
				Username string `json:"username"`
				Role     string `json:"role"`
			} `json:"members"`
		} `json:"data"`
	}
	var emails, names []string
	// Members are paginated; walk pages collecting every owner. The tenant
	// header is mandatory here: the KB lives in tenantID and the caller's
	// JWT claim may point at a different workspace, which would make WeKnora
	// reject the cross-workspace read.
	const pageSize = 100
	for page := 1; page <= 20; page++ {
		url := fmt.Sprintf("/api/v1/tenants/%s/members?page=%d&page_size=%d", tenantID, page, pageSize)
		if status, ok := g.upstreamGet(ctx, auth, tenantID, url, &out); !ok || status != http.StatusOK {
			log.Printf("review: members lookup tenant=%s failed (status %d)", tenantID, status)
			return nil, nil
		}
		for _, m := range out.Data.Members {
			if !strings.EqualFold(strings.TrimSpace(m.Role), "owner") {
				continue
			}
			email := strings.ToLower(strings.TrimSpace(m.Email))
			if email == "" {
				continue
			}
			emails = append(emails, email)
			names = append(names, firstNonEmpty(m.Username, email))
		}
		if len(out.Data.Members) < pageSize {
			break
		}
	}
	return emails, names
}

// upstreamGet performs an authenticated GET against the upstream (frontend
// nginx proxies /api/ to the app container) and decodes the JSON response.
// tenantID, when non-empty, rides along as X-Tenant-ID because WeKnora's
// auth middleware resolves the caller's workspace from it before falling
// back to the JWT claim. Returns the HTTP status plus whether the round trip
// and decode succeeded.
func (g *Gateway) upstreamGet(ctx context.Context, auth, tenantID, urlPath string, out any) (int, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(g.cfg.Upstream, "/")+urlPath, nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("X-Requested-With", "sso-gateway")
	if tenantID != "" {
		req.Header.Set("X-Tenant-ID", tenantID)
	}
	resp, err := upstreamClient.Do(req)
	if err != nil {
		log.Printf("review: upstream get %s failed: %v", urlPath, err)
		return 0, false
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, false
	}
	if json.Unmarshal(raw, out) != nil {
		log.Printf("review: upstream get %s returned undecodable body (status %d): %s", urlPath, resp.StatusCode, dingtalk.Truncate(string(raw), 200))
		return resp.StatusCode, false
	}
	return resp.StatusCode, true
}

// upstreamClient is separate from the DingTalk client: uploads replay through
// it and can legitimately take minutes for large files.
var upstreamClient = &http.Client{Timeout: 10 * time.Minute}

// ---- decisions ----

// RefreshPendingReviewers re-resolves the space owners for every pending
// item left over from an older build, which recorded the KB creator as the
// sole reviewer. Each lookup replays the tenant member list with the
// uploader's captured credentials; on failure the recorded reviewers are
// kept as-is. Best effort at startup only.
func (g *Gateway) RefreshPendingReviewers() {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for _, item := range g.review.List(reviewstore.ReviewPending) {
		if item.TenantID == "" {
			continue
		}
		emails, names := g.resolveReviewers(ctx, item.AuthHeader, kbInfo{TenantID: item.TenantID})
		if len(emails) == 0 {
			log.Printf("review: refresh kept recorded reviewers for %s (lookup failed)", item.ID)
			continue
		}
		g.review.UpdateReviewers(item.ID, emails, names)
		log.Printf("review: refreshed reviewers for %s -> %v", item.ID, emails)
	}
}

// canDecide reports whether a session may act on an item: any of the
// resolved space owners, or anyone on the REVIEW_ADMINS list.
func (g *Gateway) canDecide(sess *auth.SessionClaims, item *reviewstore.ReviewItem) bool {
	if item.IsReviewer(sess.Email) {
		return true
	}
	email := strings.ToLower(sess.Email)
	for _, admin := range g.cfg.ReviewAdmins {
		if email == admin {
			return true
		}
	}
	return false
}

// ApproveItem replays the held request against the upstream. Ingestion walks
// a credential chain (uploader as captured, then the approver — see
// credentialChain), so approval no longer fails just because the uploader's
// login token has since expired.
func (g *Gateway) ApproveItem(sess *auth.SessionClaims, id string) (bool, string) {
	item := g.review.Get(id)
	if item == nil {
		return false, "条目不存在或已处理"
	}
	if !g.canDecide(sess, item) {
		return false, "只有空间所有者或管理员可以审批"
	}
	return g.decideApprove(id, "web:"+sess.Email)
}

// RejectItem drops the held request and notifies the uploader via DingTalk.
func (g *Gateway) RejectItem(sess *auth.SessionClaims, id, reason string) (bool, string) {
	item := g.review.Get(id)
	if item == nil {
		return false, "条目不存在或已处理"
	}
	if !g.canDecide(sess, item) {
		return false, "只有空间所有者或管理员可以审批"
	}
	return g.decideReject(id, reason, "web:"+sess.Email)
}

// decisionCredential pairs an identity with a ready Authorization header.
type decisionCredential struct {
	email string // whose token this is (for refresh at replay time)
	auth  string
}

// credentialChain lists the identities that may ingest this item, in try
// order. First the uploader exactly as captured at submit time — when
// approval happens quickly (the normal case) their token is alive and the
// knowledge record keeps the real uploader. Then the approver: they are a
// space owner acting on a document they have just decided to accept, and on
// the web channel they are logged into WeKnora at that very moment, so their
// captured token is almost always valid. This entry is what removes the
// "上传者登录凭证已过期" class of failures — ingestion no longer depends on
// the uploader still having a live session hours or days later.
func (g *Gateway) credentialChain(item *reviewstore.ReviewItem, approver string) []decisionCredential {
	var out []decisionCredential
	if item.AuthHeader != "" {
		out = append(out, decisionCredential{email: item.UploaderEmail, auth: item.AuthHeader})
	}
	if approver != "" && !strings.EqualFold(approver, item.UploaderEmail) && g.creds != nil {
		if t := g.creds.LookupByEmail(approver); t != nil && t.Access != "" {
			out = append(out, decisionCredential{email: approver, auth: "Bearer " + t.Access})
		}
	}
	return out
}

// actorEmail extracts the human email from a decision actor tag
// ("web:a@b.c" / "dingtalk:a@b.c"). Tagless legacy actors yield "".
func actorEmail(actor string) string {
	if i := strings.Index(actor, ":"); i >= 0 {
		return strings.TrimSpace(actor[i+1:])
	}
	return ""
}

// replayWithCredentials runs one replay attempt for a single identity: on a
// 401 it mints a fresh access token from that identity's stored refresh
// token (when refresh is enabled) and retries once. item.AuthHeader is kept
// in sync so the persisted item and audit trail reflect what was used.
func (g *Gateway) replayWithCredentials(item *reviewstore.ReviewItem, cred decisionCredential) (bool, error) {
	item.AuthHeader = cred.auth
	g.review.SetAuthHeader(item.ID, cred.auth)
	ok, replayErr := g.replay(item)
	if ok || !isAuthError(replayErr) || !g.cfg.ReviewReplayRefresh || cred.email == "" {
		return ok, replayErr
	}
	if auth, refreshed := g.refreshTokenFor(cred.email); refreshed {
		item.AuthHeader = auth
		g.review.SetAuthHeader(item.ID, auth)
		log.Printf("review: refreshed %s token, retrying replay of %s", cred.email, item.ID)
		return g.replay(item)
	}
	return ok, replayErr
}

// ingestOne runs the credential chain for one claimed batch member and
// settles its state: approved, expired (chain exhausted on 401), or released
// back to pending (403 permission / retryable failure). seedAuth, when
// non-empty, is tried first — a sibling file just ingested fine with those
// credentials, so the rest of the batch skips the stale-token 401 round
// trip. Returns ("", "") on success, otherwise (kind, cause) where kind is
// "auth" | "perm" | "other". No notifications here: the caller aggregates
// one receipt for the whole batch.
func (g *Gateway) ingestOne(item *reviewstore.ReviewItem, actor, seedAuth string) (string, string) {
	chain := g.credentialChain(item, actorEmail(actor))
	if seedAuth != "" {
		chain = append([]decisionCredential{{auth: seedAuth}}, chain...)
	}

	var ok bool
	var replayErr error
	for _, cred := range chain {
		ok, replayErr = g.replayWithCredentials(item, cred)
		if ok || (!isAuthError(replayErr) && !isPermissionError(replayErr)) {
			break
		}
	}

	// 403 can also stem from the X-Tenant-ID header older builds fabricated
	// for shared-space uploads (see the TenantID capture comment); drop the
	// header and retry with the current credentials before concluding.
	if !ok && isPermissionError(replayErr) && item.TenantID != "" {
		item.TenantID = ""
		g.review.SetTenantID(item.ID, "")
		log.Printf("review: retrying %s without X-Tenant-ID (upstream 403)", item.ID)
		ok, replayErr = g.replay(item)
	}

	if ok {
		item.DecidedBy = actor
		g.review.Finish(item.ID, reviewstore.ReviewApproved, "")
		log.Printf("review: approved id=%s title=%q by=%s", item.ID, item.Title, actor)
		return "", ""
	}

	switch {
	case isAuthError(replayErr):
		item.DecidedBy = actor
		g.review.Finish(item.ID, reviewstore.ReviewExpired, "可用登录凭证均已失效")
		return "auth", "上传者与审批人的登录凭证均已失效且无法续期"
	case isPermissionError(replayErr):
		g.review.Release(item.ID, "无目标空间写入权限（上游 403）")
		log.Printf("review: permission denied on replay of %s (uploader=%s kb=%s)", item.ID, item.UploaderEmail, item.KBID)
		return "perm", "可用身份均无该知识库所在空间的写入权限（上传者可能已被移出空间或共享被收回）"
	default:
		if replayErr == nil {
			replayErr = fmt.Errorf("无可用凭证执行入库")
		}
		g.review.Release(item.ID, replayErr.Error())
		return "other", replayErr.Error()
	}
}

// batchNote renders " 等 N 个文件" for multi-file batches.
func batchNote(n int) string {
	if n > 1 {
		return fmt.Sprintf(" 等 %d 个文件", n)
	}
	return ""
}

// decideApprove is the shared decision core: web dialog and the DingTalk
// one-tap page both land here. The Claim latch keeps the two channels
// race-free — whichever acts first wins, the other sees the final state.
//
// Folder uploads are linked via BatchID; the first decision claims every
// pending member and ingests them in order, so one tap covers the whole
// folder and the uploader gets one receipt instead of one per file.
func (g *Gateway) decideApprove(id, actor string) (bool, string) {
	first := g.review.Claim(id)
	if first == nil {
		return false, "条目不存在或已处理"
	}

	batch := []*reviewstore.ReviewItem{first}
	if first.BatchID != "" {
		for _, m := range g.review.BatchMembers(first.BatchID) {
			if m.ID == first.ID {
				continue
			}
			if c := g.review.Claim(m.ID); c != nil {
				batch = append(batch, c)
			}
		}
	}

	var lastGood string
	okCount := 0
	var failedKind, failedMsg, failedTitle string
	for _, m := range batch {
		kind, msg := g.ingestOne(m, actor, lastGood)
		if kind == "" {
			lastGood = m.AuthHeader
			okCount++
			continue
		}
		if failedKind == "" {
			failedKind, failedMsg, failedTitle = kind, msg, displayTitle(m)
		}
	}

	total := len(batch)
	switch {
	case okCount == total:
		if total > 1 {
			g.notifyUploaderAsync(first, "审批通过", fmt.Sprintf(
				"### ✅ 审批通过\n\n**%s**%s 已通过审批，全部入库\n\n**知识库**：%s\n\n---\n\n<font color=#999999>可到 WeKnora 知识库中查看</font>",
				displayTitle(first), batchNote(total), kbLabel(first)))
			return true, fmt.Sprintf("已入库（同批 %d 个文件一并入库）", total)
		}
		g.notifyResultAsync(first, true, "")
		return true, ""

	case okCount > 0:
		g.notifyUploaderAsync(first, "入库结果", fmt.Sprintf(
			"### ⚠️ 部分入库失败\n\n**%s**%s 共 %d 个，%d 个已入库、%d 个失败\n\n**失败原因**：%s\n\n---\n\n<font color=#999999>失败文件保留在审批队列，可稍后重试</font>",
			displayTitle(first), batchNote(total), total, okCount, total-okCount, failedMsg))
		return false, fmt.Sprintf("同批 %d 个文件：%d 个入库成功，%d 个失败（%s），失败项已保留可重试",
			total, okCount, total-okCount, failedMsg)

	case failedKind == "auth":
		g.notifyUploaderAsync(first, "审批超时提醒", fmt.Sprintf(
			"### ⚠️ 审批超时\n\n**%s**%s 未完成入库：上传者与审批人的登录凭证均已失效且无法续期\n\n"+
				"**知识库**：%s\n\n---\n\n<font color=#999999>请重新登录 WeKnora 后重新上传，或联系管理员</font>",
			displayTitle(first), batchNote(total), kbLabel(first)))
		return false, "上传者与审批人的登录凭证均已失效且无法续期，无法入库；请重新登录后重新上传"

	case failedKind == "perm":
		return false, "入库失败：" + failedMsg + "；权限恢复后可重试"

	default:
		return false, "入库失败：" + failedTitle + "：" + failedMsg + "，可重试"
	}
}

// decideReject is the shared rejection core (see decideApprove). A batch
// decision rejects every member with the same reason and sends one receipt.
func (g *Gateway) decideReject(id, reason, actor string) (bool, string) {
	first := g.review.Claim(id)
	if first == nil {
		return false, "条目不存在或已处理"
	}

	batch := []*reviewstore.ReviewItem{first}
	if first.BatchID != "" {
		for _, m := range g.review.BatchMembers(first.BatchID) {
			if m.ID == first.ID {
				continue
			}
			if c := g.review.Claim(m.ID); c != nil {
				batch = append(batch, c)
			}
		}
	}

	for _, m := range batch {
		m.DecidedBy = actor
		g.review.Finish(m.ID, reviewstore.ReviewRejected, reason)
	}
	log.Printf("review: rejected id=%s title=%q by=%s reason=%q (batch=%d)", id, first.Title, actor, reason, len(batch))

	head := displayTitle(first) + batchNote(len(batch))
	text := fmt.Sprintf(
		"### ❌ 审批未通过\n\n**%s** 未通过审核，文档未入库\n\n**知识库**：%s\n\n**原因**：%s\n\n---\n\n<font color=#999999>可修改后重新提交</font>",
		head, kbLabel(first), firstNonEmpty(reason, "未填写"))
	g.notifyUploaderAsync(first, "审批未通过", text)
	return true, ""
}

// replay rebuilds and sends the original request.
func (g *Gateway) replay(item *reviewstore.ReviewItem) (bool, error) {
	f, err := g.review.OpenBody(item)
	if err != nil {
		return false, fmt.Errorf("暂存文件已丢失: %w", err)
	}
	defer f.Close()

	target := strings.TrimRight(g.cfg.Upstream, "/") + item.Path
	if item.Query != "" {
		target += "?" + item.Query
	}
	req, err := http.NewRequest(item.Method, target, f)
	if err != nil {
		return false, err
	}
	req.ContentLength = item.BodySize
	if item.ContentType != "" {
		req.Header.Set("Content-Type", item.ContentType)
	}
	req.Header.Set("Authorization", item.AuthHeader)
	if item.TenantID != "" {
		req.Header.Set("X-Tenant-ID", item.TenantID)
	}

	resp, err := upstreamClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, nil
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return false, fmt.Errorf("replay auth error: status %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusForbidden {
		return false, fmt.Errorf("replay permission error: status %d", resp.StatusCode)
	}
	return false, fmt.Errorf("upstream status %d", resp.StatusCode)
}

func isAuthError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "replay auth error")
}

func isPermissionError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "replay permission error")
}

// notifyResultAsync sends the uploader the decision receipt: approved and
// ingested, or rejected with the reason. Best effort like every push.
func (g *Gateway) notifyResultAsync(item *reviewstore.ReviewItem, approved bool, reason string) {
	if !approved && reason == "" {
		reason = "未填写"
	}
	title, markdown := resultMarkdown(item, approved, reason)
	g.notifyUploaderAsync(item, title, markdown)
}

// resultMarkdown renders the receipt card. Rejection always surfaces the
// reason prominently.
func resultMarkdown(item *reviewstore.ReviewItem, approved bool, reason string) (string, string) {
	now := time.Now().Format("2006-01-02 15:04")
	if approved {
		md := fmt.Sprintf(
			"### ✅ 审批通过\n\n**%s** 已通过审批，文档成功入库\n\n"+
				"**知识库**：%s\n\n**时间**：%s\n\n"+
				"---\n\n<font color=#999999>可到 WeKnora 知识库中查看</font>",
			displayTitle(item), kbLabel(item), now)
		return "审批通过", md
	}
	md := fmt.Sprintf(
		"### ❌ 审批未通过\n\n**%s** 未通过审核，文档未入库\n\n"+
			"**知识库**：%s\n\n**原因**：%s\n\n**时间**：%s\n\n"+
			"---\n\n<font color=#999999>可修改后重新提交</font>",
		displayTitle(item), kbLabel(item), reason, now)
	return "审批未通过", md
}

// notifyUploaderAsync maps the uploader's email back to a DingTalk unionId and
// sends the receipt via the robot chat (work-notification fallback). Best
// effort: notification failures are logged, never surfaced to the reviewer.
func (g *Gateway) notifyUploaderAsync(item *reviewstore.ReviewItem, title, markdown string) {
	if g.dt == nil || g.cfg.DingTalkAgentID == "" {
		log.Printf("review: skip notification for %s (agent_id unset or mock mode)", item.UploaderEmail)
		return
	}
	go func() {
		unionID := g.uploaderUnionID(item.UploaderEmail)
		if unionID == "" {
			log.Printf("review: no unionId bound for uploader %s, notification skipped", item.UploaderEmail)
			return
		}
		if err := g.pushDingTalk(unionID, title, markdown, nil, dingtalk.PlainText(markdown)); err != nil {
			log.Printf("review: dingtalk notify failed for %s: %v", item.UploaderEmail, err)
		}
	}()
}

// ---- DingTalk approval card ----

// pushDingTalk delivers a notification via the enterprise robot's 1:1 chat
// (lands in the chat list); when the robot channel fails (capability not
// enabled, etc.) it falls back to the work-notification drawer so pushes
// never get lost.
func (g *Gateway) pushDingTalk(unionID, title, markdown string, buttons [][2]string, fallbackText string) error {
	if g.dt == nil || g.cfg.DingTalkAgentID == "" {
		return fmt.Errorf("dingtalk push disabled")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := g.dt.NotifyRobotSingle(ctx, g.cfg.DingTalkAppKey, unionID, title, markdown); err != nil {
		log.Printf("review: robot single push failed (%v), falling back to work notification", err)
		if len(buttons) > 0 {
			return g.dt.NotifyCard(ctx, g.cfg.DingTalkAgentID, unionID, title, markdown, buttons)
		}
		return g.dt.NotifyUser(ctx, g.cfg.DingTalkAgentID, unionID, fallbackText)
	}
	return nil
}

// notifyReviewerCard pushes the approval message to every space owner: the
// submission details plus one-tap 通过/拒绝 buttons linking to a signed
// approval page personalized with the recipient's email. members carries the
// batch siblings for folder uploads (nil or single-element for standalone
// holds); the card then headlines the file count so one folder reads as one
// approval. Best effort, fire and forget.
func (g *Gateway) notifyReviewerCard(item *reviewstore.ReviewItem, members []*reviewstore.ReviewItem) {
	if g.dt == nil || g.cfg.DingTalkAgentID == "" || len(item.ReviewerEmails) == 0 {
		return
	}
	head := displayTitle(item)
	size := item.BodySize
	fileBlock := ""
	if len(members) > 1 {
		head = fmt.Sprintf("文件夹上传 · %s 等 %d 个文件", displayTitle(item), len(members))
		size = 0
		for _, m := range members {
			size += m.BodySize
		}
		// Cap the listing; the full inventory lives in the web console.
		const maxList = 8
		var b strings.Builder
		for i, m := range members {
			if i == maxList {
				b.WriteString(fmt.Sprintf("\n\n- ……共 %d 个文件", len(members)))
				break
			}
			b.WriteString(fmt.Sprintf("\n\n- %s（%s）", displayTitle(m), humanSize(m.BodySize)))
		}
		fileBlock = "**文件清单**：" + b.String()
	}
	go func() {
		for _, ownerEmail := range item.ReviewerEmails {
			unionID := g.uploaderUnionID(ownerEmail)
			if unionID == "" {
				log.Printf("review: no unionId bound for reviewer %s, card skipped", ownerEmail)
				continue
			}
			title := "文档审批提醒"
			markdown := fmt.Sprintf(
				"### 📋 %s\n\n**%s** 已提交审批，等待您处理\n\n"+
					"**知识库**：%s\n\n**上传人**：%s\n\n**大小**：%s\n\n%s\n\n**时间**：%s\n\n"+
					"---\n\n"+
					"**[%s](%s)**\n\n"+
					"**[%s](%s)**\n\n"+
					"**[%s](%s)**\n\n"+
					"<font color=#999999>也可到 WeKnora 网页端处理</font>",
				title, head, kbLabel(item),
				item.UploaderName, humanSize(size), fileBlock,
				item.CreatedAt.Format("2006-01-02 15:04"),
				"查看审批文件", g.approveURL(item, "view", ownerEmail),
				"通过并入库", g.approveURL(item, "approve", ownerEmail),
				"拒绝", g.approveURL(item, "reject", ownerEmail))
			fallback := fmt.Sprintf("您有一条文档审批待处理：%s（知识库%s，上传人 %s）。",
				head, kbLabel(item), item.UploaderName)
			buttons := [][2]string{
				{"通过并入库", g.approveURL(item, "approve", ownerEmail)},
				{"拒绝", g.approveURL(item, "reject", ownerEmail)},
			}
			if err := g.pushDingTalk(unionID, title, markdown, buttons, fallback); err != nil {
				log.Printf("review: reviewer push failed for %s: %v", ownerEmail, err)
			} else {
				log.Printf("review: approval push sent to reviewer %s for %s", ownerEmail, item.ID)
			}
		}
	}()
}

// broadcastHold mirrors the pending submission into a group robot webhook
// (read-only visibility). members carries the batch for folder uploads
// (nil for standalone holds). Fire and forget.
func (g *Gateway) broadcastHold(item *reviewstore.ReviewItem, members []*reviewstore.ReviewItem) {
	if g.cfg.ReviewBotWebhook == "" {
		return
	}
	fileLine := fmt.Sprintf("- **文档**：%s", item.Title)
	if len(members) > 1 {
		fileLine = fmt.Sprintf("- **文档**：文件夹上传，%s 等 %d 个文件", item.Title, len(members))
	}
	lines := []string{
		fileLine,
		fmt.Sprintf("- **知识库**：%s", item.KBName),
		fmt.Sprintf("- **上传人**：%s", item.UploaderName),
		fmt.Sprintf("- **大小**：%s", humanSize(item.BodySize)),
		fmt.Sprintf("- **时间**：%s", item.CreatedAt.Format("2006-01-02 15:04")),
		fmt.Sprintf("- **审核人**：%s", reviewerLabel(item)),
	}
	const maxList = 8
	for i, m := range members {
		if i == maxList {
			lines = append(lines, fmt.Sprintf("- ……共 %d 个文件", len(members)))
			break
		}
		lines = append(lines, fmt.Sprintf("  - %s", m.Title))
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := dingtalk.NotifyWebhook(ctx, g.cfg.ReviewBotWebhook, "文档审批提醒", lines); err != nil {
			log.Printf("review: group broadcast failed: %v", err)
		}
	}()
}

func humanSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/1024/1024)
	}
}

// ---- one-tap approval tokens ----

// actionTokenSig signs item|act|exp[|actor] with the gateway's state key.
// The token travels inside the DingTalk card to a specific owner; actor
// personalizes each owner's link so the audit trail records who tapped. An
// empty actor reproduces the legacy pre-multi-owner signature, so links from
// items held by older builds keep working.
func (g *Gateway) actionTokenSig(itemID, act string, exp int64, actor string) string {
	body := fmt.Sprintf("%s|%s|%d", itemID, act, exp)
	if actor != "" {
		body += "|" + actor
	}
	return base64.RawURLEncoding.EncodeToString(g.signer.MAC(body))
}

// verifyActionToken checks act validity, expiry and signature. "view" is the
// read-only variant that lets the DingTalk card open the original file.
func (g *Gateway) verifyActionToken(itemID, act string, exp int64, actor, sig string) bool {
	switch act {
	case "approve", "reject", "view":
	default:
		return false
	}
	if exp <= 0 || time.Now().Unix() > exp {
		return false
	}
	return hmac.Equal([]byte(g.actionTokenSig(itemID, act, exp, actor)), []byte(sig))
}

// approveURL builds the one-tap approval link embedded in the DingTalk card.
// actor is the owner email the card is addressed to, signed into the token.
func (g *Gateway) approveURL(item *reviewstore.ReviewItem, act, actor string) string {
	exp := time.Now().Add(g.cfg.ReviewTokenTTL).Unix()
	sig := g.actionTokenSig(item.ID, act, exp, actor)
	u := fmt.Sprintf("%s/sso/approve?item=%s&act=%s&exp=%d&sig=%s",
		g.cfg.PublicBaseURL, url.QueryEscape(item.ID), act, exp, url.QueryEscape(sig))
	if actor != "" {
		u += "&by=" + url.QueryEscape(actor)
	}
	return u
}

// uploaderUnionID reverses resolveEmail: synthetic addresses carry the
// unionId inline, real addresses are looked up in the binding store.
func (g *Gateway) uploaderUnionID(email string) string {
	if strings.HasPrefix(email, "dt_") && strings.HasSuffix(email, "@dingtalk.local") {
		return strings.TrimSuffix(strings.TrimPrefix(email, "dt_"), "@dingtalk.local")
	}
	return g.store.UnionIDByEmail(email)
}

// ---- display helpers ----

// extractTitle pulls a human-readable name out of the spooled body. It reads
// the temp spool (the item is not persisted yet).
func extractTitle(kind, spoolPath, contentType string) string {
	switch kind {
	case "file":
		return multipartFileName(spoolPath, contentType)
	case "url":
		return jsonField(spoolPath, "title", "file_name", "url")
	case "manual", "manual-update", "wiki":
		return jsonField(spoolPath, "title")
	case "faq":
		return "FAQ 内容"
	}
	return ""
}

// multipartFileName reads just the first part's headers (the frontend sends
// the file first) to get the original filename without loading the body.
func multipartFileName(spoolPath, contentType string) string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["boundary"] == "" {
		return ""
	}
	f, err := os.Open(spoolPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	part, err := multipart.NewReader(f, params["boundary"]).NextPart()
	if err != nil {
		return ""
	}
	if name := path.Base(part.FileName()); name != "" && name != "." {
		return name
	}
	return part.FormName()
}

// jsonField decodes a small set of candidate keys from a JSON body.
func jsonField(bodyFile string, keys ...string) string {
	raw, err := os.ReadFile(bodyFile)
	if err != nil {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	for _, key := range keys {
		if v, ok := payload[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
