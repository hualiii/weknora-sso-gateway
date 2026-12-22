package server

import (
	"fmt"
	"html"
	"net/http"
	"strings"

	"weknora-sso-gateway/internal/reviewstore"
)

// One-tap approval page for DingTalk cards. The card button carries an HMAC
// token (see review.go actionTokenSig); presenting it authorizes the decision
// — no web session involved. Mobile-first since it opens inside the DingTalk
// in-app browser.

const approvePageShell = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>%s</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body { font-family: -apple-system, "PingFang SC", "Microsoft YaHei", sans-serif;
         background: #f6f7f9; color: #1f2937; min-height: 100vh;
         display: flex; align-items: center; justify-content: center; padding: 16px; }
  .card { background: #fff; border-radius: 12px; box-shadow: 0 4px 24px rgba(0,0,0,.08);
          width: 100%%; max-width: 420px; padding: 24px 20px; }
  .card h1 { font-size: 17px; margin-bottom: 16px; display: flex; align-items: center; gap: 8px; }
  .dot { width: 8px; height: 8px; border-radius: 50%%; background: #2ba471; flex-shrink: 0; }
  table { width: 100%%; border-collapse: collapse; margin-bottom: 20px; }
  td { padding: 7px 0; font-size: 14px; vertical-align: top; }
  td.k { color: #6b7280; width: 76px; white-space: nowrap; }
  td.v { font-weight: 500; word-break: break-all; }
  .hint { font-size: 13px; color: #6b7280; margin-bottom: 18px; line-height: 1.6; }
  textarea { width: 100%%; border: 1px solid #e5e7eb; border-radius: 8px; padding: 10px;
             font-size: 14px; font-family: inherit; min-height: 72px; margin-bottom: 16px; resize: vertical; }
  button.big { width: 100%%; padding: 12px; font-size: 15px; font-weight: 600; border: none;
               border-radius: 8px; cursor: pointer; margin-bottom: 10px; }
  button.confirm { background: #2ba471; color: #fff; }
  button.reject { background: #d54941; color: #fff; }
  button.ghost { background: #f3f4f6; color: #6b7280; }
  .state { text-align: center; padding: 12px 0 4px; }
  .state .icon { font-size: 44px; margin-bottom: 10px; }
  .state .msg { font-size: 15px; font-weight: 600; margin-bottom: 6px; }
  .state .sub { font-size: 13px; color: #6b7280; }
  .ok { color: #2ba471; } .bad { color: #d54941; } .warn { color: #ed7b2f; }
</style>
</head>
<body>
<div class="card">%s</div>
</body>
</html>`

func renderApprovePage(title, bodyHTML string) string {
	return fmt.Sprintf(approvePageShell, html.EscapeString(title), bodyHTML)
}

// parseActionToken extracts and verifies item/act/exp/by/sig from the
// request. ParseForm merges URL query and urlencoded body, so the token
// works from either the card link (GET) or the confirmation form (POST).
// `by` is the owner the link was signed for; legacy links carry none.
func (g *Gateway) parseActionToken(r *http.Request) (string, string, string, bool) {
	_ = r.ParseForm()
	q := r.Form
	itemID := q.Get("item")
	act := q.Get("act")
	exp, _ := parseUnix(q.Get("exp"))
	actor := strings.TrimSpace(q.Get("by"))
	sig := q.Get("sig")
	if itemID == "" || !g.verifyActionToken(itemID, act, exp, actor, sig) {
		return "", "", "", false
	}
	return itemID, act, actor, true
}

func parseUnix(s string) (int64, bool) {
	var n int64
	neg := false
	for i, c := range s {
		if i == 0 && c == '-' {
			neg = true
			continue
		}
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	if neg {
		n = -n
	}
	return n, true
}

// handleApprovePage renders the confirmation page (token-gated). The act
// =view variant streams the original file inline instead — that is what the
// card's 查看审批文件 link points at.
func (g *Gateway) handleApprovePage(w http.ResponseWriter, r *http.Request) {
	itemID, act, actor, ok := g.parseActionToken(r)
	if !ok {
		writeApproveState(w, "warn", "链接无效", "审批链接无效或已过期，请让上传者重新提交。")
		return
	}
	item := g.review.Get(itemID)
	if item == nil {
		writeApproveState(w, "warn", "条目不存在", "该审批条目不存在或已被清理。")
		return
	}
	if act == "view" {
		if item.Status != reviewstore.ReviewPending {
			// The spool is deleted once decided, so point at the ingested
			// document instead of a dead download.
			g.writeApproveStateForItem(w, item)
			return
		}
		g.serveSpool(w, r, item, true)
		return
	}
	if item.Status != reviewstore.ReviewPending {
		g.writeApproveStateForItem(w, item)
		return
	}

	reject := act == "reject"
	title := "通过并入库"
	btnClass, btnText := "confirm", "确认通过"
	action := "approve"
	if reject {
		title = "拒绝入库"
		btnClass, btnText = "reject", "确认拒绝"
		action = "reject"
	}

	var reasonBlock string
	if reject {
		reasonBlock = `<div class="hint">拒绝原因（可留空，将通知上传者）：</div>
<textarea name="reason" placeholder="例如：内容与知识库主题不符"></textarea>`
	}
	byField := ""
	if actor != "" {
		byField = `<input type="hidden" name="by" value="` + html.EscapeString(actor) + `">`
	}

	body := `<h1><span class="dot"></span>` + title + `</h1>
<table>
  <tr><td class="k">文档</td><td class="v">` + html.EscapeString(item.Title) + `</td></tr>
  <tr><td class="k">知识库</td><td class="v">` + html.EscapeString(item.KBName) + `</td></tr>
  <tr><td class="k">上传人</td><td class="v">` + html.EscapeString(item.UploaderName) + `</td></tr>
  <tr><td class="k">大小</td><td class="v">` + humanSize(item.BodySize) + `</td></tr>
  <tr><td class="k">时间</td><td class="v">` + item.CreatedAt.Format("2006-01-02 15:04") + `</td></tr>
</table>` + reasonBlock + `
<div class="hint">确认后立即生效：` + ternText(action == "approve", "文档将进入知识库并开始解析。", "文档将被丢弃，并通知上传者。") + `</div>
<form method="post" action="/sso/approve/confirm">
  <input type="hidden" name="item" value="` + html.EscapeString(item.ID) + `">
  <input type="hidden" name="act" value="` + action + `">
  <input type="hidden" name="exp" value="` + html.EscapeString(r.URL.Query().Get("exp")) + `">
  <input type="hidden" name="sig" value="` + html.EscapeString(r.URL.Query().Get("sig")) + `">` + byField + `
  <button class="big ` + btnClass + `" type="submit">` + btnText + `</button>
</form>
<form method="post" action="/sso/approve/confirm">
  <input type="hidden" name="item" value="` + html.EscapeString(item.ID) + `">
  <input type="hidden" name="act" value="` + action + `">
  <input type="hidden" name="exp" value="` + html.EscapeString(r.URL.Query().Get("exp")) + `">
  <input type="hidden" name="sig" value="` + html.EscapeString(r.URL.Query().Get("sig")) + `">` + byField + `
  <input type="hidden" name="cancel" value="1">
  <button class="big ghost" type="submit">取消，稍后处理</button>
</form>`
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(renderApprovePage(title, body)))
}

// handleApproveConfirm executes the decision (token-gated) and renders the
// result page.
func (g *Gateway) handleApproveConfirm(w http.ResponseWriter, r *http.Request) {
	itemID, act, actor, ok := g.parseActionToken(r)
	if !ok {
		writeApproveState(w, "warn", "链接无效", "审批链接无效或已过期，请让上传者重新提交。")
		return
	}
	if r.Form.Get("cancel") == "1" {
		writeApproveState(w, "ok", "已取消", "未做任何改动，条目保持待审批状态。")
		return
	}
	item := g.review.Get(itemID)
	if item == nil {
		writeApproveState(w, "warn", "条目不存在", "该审批条目不存在或已被清理。")
		return
	}

	// Actor for the audit trail: personalized links carry the owner the card
	// was signed for; legacy links fall back to a generic owner label.
	dingtalkActor := "dingtalk:owner"
	if actor != "" {
		dingtalkActor = "dingtalk:" + actor
	}

	var outcome bool
	var msg string
	if act == "approve" {
		outcome, msg = g.decideApprove(item.ID, dingtalkActor)
	} else {
		outcome, msg = g.decideReject(item.ID, strings.TrimSpace(r.Form.Get("reason")), dingtalkActor)
	}

	if !outcome && strings.Contains(msg, "可重试") {
		writeApproveState(w, "bad", "操作失败", msg)
		return
	}
	g.writeApproveStateForItem(w, item)
}

// writeApproveStateForItem renders the current terminal state of an item —
// what an old card shows after the decision happened elsewhere.
func (g *Gateway) writeApproveStateForItem(w http.ResponseWriter, item *reviewstore.ReviewItem) {
	switch item.Status {
	case reviewstore.ReviewApproved:
		writeApproveState(w, "ok", "该文档已通过审批", "文档已进入知识库「"+item.KBName+"」。")
	case reviewstore.ReviewRejected:
		msg := "该文档未通过审批"
		if item.LastError != "" {
			msg += "：" + item.LastError
		}
		writeApproveState(w, "bad", msg, "上传者已收到通知。")
	case reviewstore.ReviewExpired:
		writeApproveState(w, "warn", "该文档已过期", "所有可用登录凭证均已失效且无法续期，需重新登录后重新提交。")
	default:
		writeApproveState(w, "warn", "条目仍在待审批", "尚未做出决定，请返回处理。")
	}
}

func writeApproveState(w http.ResponseWriter, tone, msg, sub string) {
	body := `<div class="state"><div class="icon ` + tone + `">` + toneIcon(tone) + `</div>
<div class="msg ` + tone + `">` + html.EscapeString(msg) + `</div>
<div class="sub">` + html.EscapeString(sub) + `</div></div>`
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(renderApprovePage(msg, body)))
}

func toneIcon(tone string) string {
	switch tone {
	case "ok":
		return "✔"
	case "bad":
		return "✖"
	default:
		return "!"
	}
}

func ternText(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}
