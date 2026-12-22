package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"weknora-sso-gateway/internal/reviewstore"
)

// reviewPageHTML is the reviewer console served at /sso/review. Single file,
// inline CSS/JS, no build step — same pattern as the injected login snippets
// in proxy.go. It talks to the JSON API below and refreshes on demand.
const reviewPageHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>文档上传审核</title>
<style>
  :root { --line:#e5e7eb; --ink:#1f2937; --mut:#6b7280; --brand:#2563eb; }
  * { box-sizing: border-box; }
  body { margin:0; font: 14px/1.6 -apple-system, "PingFang SC", "Microsoft YaHei", sans-serif; color:var(--ink); background:#f6f7f9; }
  header { background:#fff; border-bottom:1px solid var(--line); padding:14px 24px; display:flex; align-items:center; gap:16px; }
  header h1 { font-size:16px; margin:0; }
  header .who { color:var(--mut); font-size:12px; }
  header .refresh { margin-left:auto; }
  main { max-width:1080px; margin:24px auto; padding:0 16px; }
  .tabs { display:flex; gap:8px; margin-bottom:12px; }
  .tabs button { border:1px solid var(--line); background:#fff; border-radius:6px; padding:4px 14px; cursor:pointer; color:var(--mut); }
  .tabs button.on { color:var(--brand); border-color:var(--brand); background:#eff6ff; }
  .card { background:#fff; border:1px solid var(--line); border-radius:10px; padding:14px 18px; margin-bottom:12px; }
  .card .top { display:flex; align-items:baseline; gap:10px; flex-wrap:wrap; }
  .card .title { font-weight:600; font-size:15px; }
  .badge { font-size:12px; padding:1px 8px; border-radius:99px; }
  .badge.pending { background:#fff7ed; color:#c2410c; }
  .badge.approved { background:#ecfdf5; color:#047857; }
  .badge.rejected { background:#fef2f2; color:#b91c1c; }
  .badge.expired { background:#f3f4f6; color:#6b7280; }
  .meta { color:var(--mut); font-size:12px; margin-top:4px; }
  .err { color:#b91c1c; font-size:12px; margin-top:4px; white-space:pre-wrap; }
  .actions { margin-top:10px; display:flex; gap:8px; }
  button.act { border-radius:6px; border:1px solid var(--line); padding:5px 16px; cursor:pointer; background:#fff; }
  button.act.approve { background:var(--brand); border-color:var(--brand); color:#fff; }
  button.act:disabled { opacity:.5; cursor:not-allowed; }
  .empty { color:var(--mut); text-align:center; padding:48px 0; }
  a.dl { color:var(--brand); text-decoration:none; font-size:12px; }
  #toast { position:fixed; left:50%; bottom:32px; transform:translateX(-50%); background:#111827; color:#fff;
           padding:8px 18px; border-radius:8px; font-size:13px; opacity:0; transition:opacity .2s; pointer-events:none; }
</style>
</head>
<body>
<header>
  <h1>文档上传审核</h1>
  <span class="who" id="who"></span>
  <button class="act refresh" onclick="load()">刷新</button>
</header>
<main>
  <div class="tabs" id="tabs">
    <button data-s="pending" class="on">待审核</button>
    <button data-s="approved">已通过</button>
    <button data-s="rejected">已拒绝</button>
    <button data-s="expired">已过期</button>
    <button data-s="">全部</button>
  </div>
  <div id="list"><div class="empty">加载中…</div></div>
</main>
<div id="toast"></div>
<script>
var statusFilter = 'pending';
var me = null;

// The gateway session cookie is normally issued at DingTalk login. If this
// browser logged in before that (or via the password allowlist), the first
// API call below carries the SPA's WeKnora token instead; the gateway
// verifies it upstream and sets the cookie in the response.
function authHeaders() {
  var h = {};
  var token = localStorage.getItem('weknora_token');
  if (token) h['Authorization'] = 'Bearer ' + token;
  return h;
}

function toast(msg) {
  var t = document.getElementById('toast');
  t.textContent = msg; t.style.opacity = 1;
  clearTimeout(t.__h); t.__h = setTimeout(function(){ t.style.opacity = 0; }, 3500);
}

document.getElementById('tabs').addEventListener('click', function(e){
  if (!e.target.dataset.s && e.target.dataset.s !== '') return;
  statusFilter = e.target.dataset.s;
  Array.prototype.forEach.call(this.children, function(b){ b.classList.toggle('on', b === e.target); });
  load();
});

function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"]/g, function(c){
    return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c];
  });
}

function fmtSize(n) {
  if (n == null) return '';
  if (n < 1024) return n + ' B';
  if (n < 1048576) return (n/1024).toFixed(1) + ' KB';
  return (n/1048576).toFixed(1) + ' MB';
}

function showLoginHint() {
  document.getElementById('list').innerHTML =
    '<div class="empty">尚未登录或登录已过期。<br>请先<a href="/">打开 WeKnora 首页完成登录</a>，再回到本页刷新。</div>';
}

function load() {
  fetch('/sso/review/api/items', {headers: authHeaders()}).then(function(r){
    if (r.status === 401) { showLoginHint(); throw 0; }
    return r.json();
  }).then(function(d){
    if (!d.success) { toast(d.message || '加载失败'); return; }
    me = d.data.me;
    document.getElementById('who').textContent = me.email + (d.data.admin_view ? '（管理员视角，可见全部）' : '');
    var items = d.data.items.filter(function(it){ return !statusFilter || it.status === statusFilter; });
    if (!items.length) {
      document.getElementById('list').innerHTML = '<div class="empty">暂无' + (statusFilter==='pending'?'待审核':'') + '条目</div>';
      return;
    }
    document.getElementById('list').innerHTML = items.map(function(it){
      var canAct = it.status === 'pending';
      var dl = it.body_size > 0 && it.status === 'pending'
        ? ' · <a class="dl" href="/sso/review/api/items/' + esc(it.id) + '/file" target="_blank">查看原文件</a>' : '';
      var files = '';
      if (it.batch_count > 1) {
        var names = (it.batch_titles || []).slice(0, 8).map(esc).join('、');
        var more = (it.batch_titles || []).length > 8 ? ' 等' : '';
        files = '<div class="meta">📁 文件夹上传 · 共 ' + it.batch_count + ' 个文件（一次审批整批处理）：'
          + names + more + '</div>';
      }
      return '<div class="card">'
        + '<div class="top"><span class="title">' + esc(it.title || '(未命名)') + '</span>'
        + (it.batch_count > 1 ? '<span class="badge pending">📁 等 ' + it.batch_count + ' 个文件</span>' : '')
        + '<span class="badge ' + esc(it.status) + '">' + esc(it.status) + '</span>'
        + '<span class="meta">' + esc(it.kb_name || it.kb_id) + (it.kb_type ? ' · ' + esc(it.kb_type) : '') + ' · ' + fmtSize(it.body_size) + dl + '</span></div>'
        + files
        + '<div class="meta">上传者：' + esc(it.uploader_name || it.uploader_email) + ' · ' + esc(it.created_at)
        + (it.reviewer_name || it.reviewer_email ? ' · 审核人：' + esc(it.reviewer_name || it.reviewer_email) : ' · 审核人：管理员')
        + '</div>'
        + (it.last_error ? '<div class="err">' + esc(it.last_error) + '</div>' : '')
        + (canAct ? '<div class="actions">'
          + '<button class="act approve" onclick="decide(\'' + esc(it.id) + '\', true)">通过并入库</button>'
          + '<button class="act" onclick="decide(\'' + esc(it.id) + '\', false)">拒绝</button>'
          + '</div>' : '')
        + '</div>';
    }).join('');
  }).catch(function(){});
}

function decide(id, approve) {
  var reason = '';
  if (!approve) {
    reason = prompt('拒绝原因（可留空，将通知上传者）：');
    if (reason === null) return;
  }
  var h = authHeaders();
  h['Content-Type'] = 'application/json';
  fetch('/sso/review/api/items/' + id + '/' + (approve ? 'approve' : 'reject'), {
    method: 'POST',
    headers: h,
    body: JSON.stringify({reason: reason})
  }).then(function(r){ return r.json(); }).then(function(d){
    toast(d.message || (d.success ? '已处理' : '处理失败'));
    load();
  }).catch(function(){ toast('请求失败'); });
}

load();
</script>
</body>
</html>`

// handleReviewPage serves the reviewer console.
func (g *Gateway) handleReviewPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(reviewPageHTML))
}

// handleReviewItems lists what the session may act on and what they
// submitted. `items` follows the decide-visibility rule (matched reviewer,
// unassigned fallback, or admin); `mine` is the uploader's own submission
// history for the sidebar menu's 我的提交 view.
func (g *Gateway) handleReviewItems(w http.ResponseWriter, r *http.Request) {
	sess := sessionOf(r)
	email := strings.ToLower(sess.Email)
	isAdmin := false
	for _, admin := range g.cfg.ReviewAdmins {
		if email == admin {
			isAdmin = true
			break
		}
	}

	all := g.review.List("")
	items := make([]*reviewstore.ReviewItem, 0)
	mine := make([]*reviewstore.ReviewItem, 0)
	pendingForMe := 0
	for _, item := range all {
		if item.UploaderEmail != "" && item.UploaderEmail == email {
			mine = append(mine, item)
		}
		// Folder-upload siblings are represented by their root row (one
		// approval for the whole folder); they still appear in the
		// uploader's own submission history above.
		if item.BatchID != "" && item.BatchID != item.ID {
			continue
		}
		canSee := isAdmin || !item.HasReviewer() || item.IsReviewer(email)
		if canSee {
			if item.BatchID != "" {
				members := g.review.BatchMembers(item.BatchID)
				item.BatchCount = len(members)
				item.BatchTitles = make([]string, 0, len(members))
				for _, m := range members {
					item.BatchTitles = append(item.BatchTitles, m.Title)
				}
			}
			items = append(items, item)
			if item.Status == reviewstore.ReviewPending && g.canDecide(sess, item) {
				pendingForMe++
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": map[string]any{
			"me":             map[string]string{"email": sess.Email, "name": sess.Name},
			"admin_view":     isAdmin,
			"can_review":     isAdmin || pendingForMe > 0,
			"pending_for_me": pendingForMe,
			"items":          items,
			"mine":           mine,
		},
	})
}

// handleReviewItemAction dispatches /sso/review/api/items/{id}/{file,approve,reject}.
func (g *Gateway) handleReviewItemAction(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// sso / review / api / items / {id} / action
	if len(parts) != 6 {
		http.NotFound(w, r)
		return
	}
	id, action := parts[4], parts[5]

	sess := sessionOf(r)
	item := g.review.Get(id)
	if item == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "条目不存在"})
		return
	}
	if !g.canDecide(sess, item) {
		writeJSON(w, http.StatusForbidden, map[string]any{"success": false, "message": "只有空间所有者或管理员可以操作"})
		return
	}

	switch action {
	case "file":
		g.serveSpool(w, r, item, false)
	case "approve":
		ok, msg := g.ApproveItem(sess, id)
		writeJSON(w, ternary(ok, http.StatusOK, http.StatusBadRequest), map[string]any{
			"success": ok, "message": msg,
		})
	case "reject":
		reason := ""
		var payload struct {
			Reason string `json:"reason"`
		}
		if err := decodeJSONBody(r, &payload); err == nil {
			reason = strings.TrimSpace(payload.Reason)
		}
		ok, msg := g.RejectItem(sess, id, reason)
		writeJSON(w, ternary(ok, http.StatusOK, http.StatusBadRequest), map[string]any{
			"success": ok, "message": msg,
		})
	default:
		http.NotFound(w, r)
	}
}

// serveSpool streams the original upload back to the reviewer. The stored
// Content-Type lets the browser preview text/markdown/images inline. The
// DingTalk card uses inline so the file previews right in the chat; the web
// dialog downloads it as an attachment.
func (g *Gateway) serveSpool(w http.ResponseWriter, r *http.Request, item *reviewstore.ReviewItem, inline bool) {
	f, err := g.review.OpenBody(item)
	if err != nil {
		http.Error(w, "暂存文件已不存在", http.StatusNotFound)
		return
	}
	defer f.Close()

	ct := item.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	// Never let the browser execute an upload on our origin.
	if strings.HasPrefix(ct, "text/html") || strings.Contains(ct, "javascript") {
		ct = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	name := sanitizeFilename(item.Title)
	if name == "" {
		name = item.ID
	}
	disposition := "attachment"
	if inline {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", disposition+"; filename=\""+name+"\"; filename*=UTF-8''"+url.QueryEscape(name))
	w.Header().Set("Content-Length", strconv.FormatInt(item.BodySize, 10))
	_, _ = io.Copy(w, f)
}

// handleApproveFile serves the original file for the DingTalk card's 查看审批
// 文件 link, gated by the same HMAC token family (act=view) and rendered
// inline so DingTalk previews it natively.
func (g *Gateway) handleApproveFile(w http.ResponseWriter, r *http.Request) {
	itemID, act, _, ok := g.parseActionToken(r)
	if !ok || act != "view" {
		http.Error(w, "链接无效或已过期", http.StatusForbidden)
		return
	}
	item := g.review.Get(itemID)
	if item == nil {
		http.Error(w, "该审批条目不存在或已被清理", http.StatusNotFound)
		return
	}
	g.serveSpool(w, r, item, true)
}

func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\"", "")
	name = strings.ReplaceAll(name, "\\", "_")
	name = strings.ReplaceAll(name, "/", "_")
	return strings.TrimSpace(name)
}

func decodeJSONBody(r *http.Request, out any) error {
	defer r.Body.Close()
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(out)
}

func ternary(cond bool, a, b int) int {
	if cond {
		return a
	}
	return b
}
