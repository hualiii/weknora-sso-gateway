package dingtalk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"weknora-sso-gateway/internal/config"
)

const (
	dingTalkAPIBase = "https://api.dingtalk.com"
	dingTalkOAPI    = "https://oapi.dingtalk.com"
)

// DingTalk wraps the handful of endpoints this gateway needs. Everything the
// official SDK would do is inlined here so the binary stays dependency free.
type DingTalk struct {
	appKey    string
	appSecret string
	corpID    string
	client    *http.Client

	mu         sync.Mutex
	corpToken  string
	corpExpiry time.Time
}

func NewDingTalk(cfg *config.Config) *DingTalk {
	return &DingTalk{
		appKey:    cfg.DingTalkAppKey,
		appSecret: cfg.DingTalkAppSecret,
		corpID:    cfg.DingTalkCorpID,
		client:    &http.Client{Timeout: 15 * time.Second},
	}
}

// Profile is the normalised identity we hand back to WeKnora.
type Profile struct {
	UnionID string
	OpenID  string
	Email   string
	Name    string
	Mobile  string
	UserID  string
	DeptIDs []int64
}

type dingTokenResponse struct {
	AccessToken string `json:"accessToken"`
	CorpID      string `json:"corpId"`
	ExpireIn    int64  `json:"expireIn"`
	Message     string `json:"message"`
	Code        string `json:"code"`
}

// ExchangeCode swaps the DingTalk authorization code for a user access token.
// Note the JSON body: this endpoint does not accept form encoding.
func (d *DingTalk) ExchangeCode(ctx context.Context, code string) (string, error) {
	payload, _ := json.Marshal(map[string]string{
		"clientId":     d.appKey,
		"clientSecret": d.appSecret,
		"code":         code,
		"grantType":    "authorization_code",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		dingTalkAPIBase+"/v1.0/oauth2/userAccessToken", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	var out dingTokenResponse
	if err := d.doJSON(req, &out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("dingtalk returned no access token (code=%s message=%s)", out.Code, out.Message)
	}
	if d.corpID != "" && out.CorpID != "" && out.CorpID != d.corpID {
		return "", fmt.Errorf("dingtalk corp mismatch: expected %s got %s", d.corpID, out.CorpID)
	}
	return out.AccessToken, nil
}

type dingMeResponse struct {
	Nick      string `json:"nick"`
	AvatarURL string `json:"avatarUrl"`
	Mobile    string `json:"mobile"`
	OpenID    string `json:"openId"`
	UnionID   string `json:"unionId"`
	Email     string `json:"email"`
	StateCode string `json:"stateCode"`
	Message   string `json:"message"`
	Code      string `json:"code"`
}

// FetchMe returns the scanning user's identity. The custom header name is the
// reason this cannot reuse a generic OAuth client.
func (d *DingTalk) FetchMe(ctx context.Context, accessToken string) (*Profile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		dingTalkAPIBase+"/v1.0/contact/users/me", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-acs-dingtalk-access-token", accessToken)

	var out dingMeResponse
	if err := d.doJSON(req, &out); err != nil {
		return nil, err
	}
	if out.UnionID == "" {
		return nil, fmt.Errorf("dingtalk returned no unionId (code=%s message=%s)", out.Code, out.Message)
	}
	return &Profile{
		UnionID: out.UnionID,
		OpenID:  out.OpenID,
		Email:   strings.TrimSpace(out.Email),
		Name:    strings.TrimSpace(out.Nick),
		Mobile:  strings.TrimSpace(out.Mobile),
	}, nil
}

// Enrich fills in the corporate email, real name and departments. Only
// available to internal apps with Contact.User.Read; callers treat any error
// here as non-fatal and fall back to what FetchMe returned.
func (d *DingTalk) Enrich(ctx context.Context, p *Profile) error {
	token, err := d.corpAccessToken(ctx)
	if err != nil {
		return err
	}
	userID, err := d.userIDByUnionID(ctx, token, p.UnionID)
	if err != nil {
		return err
	}
	p.UserID = userID
	return d.applyUserDetail(ctx, token, p)
}

func (d *DingTalk) corpAccessToken(ctx context.Context) (string, error) {
	d.mu.Lock()
	if d.corpToken != "" && time.Now().Before(d.corpExpiry) {
		token := d.corpToken
		d.mu.Unlock()
		return token, nil
	}
	d.mu.Unlock()

	url := fmt.Sprintf("%s/gettoken?appkey=%s&appsecret=%s", dingTalkOAPI, d.appKey, d.appSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	var out struct {
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := d.doJSON(req, &out); err != nil {
		return "", err
	}
	if out.ErrCode != 0 || out.AccessToken == "" {
		return "", fmt.Errorf("dingtalk gettoken failed: errcode=%d errmsg=%s", out.ErrCode, out.ErrMsg)
	}

	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 7200 * time.Second
	}
	d.mu.Lock()
	d.corpToken = out.AccessToken
	d.corpExpiry = time.Now().Add(ttl - 5*time.Minute)
	d.mu.Unlock()
	return out.AccessToken, nil
}

func (d *DingTalk) userIDByUnionID(ctx context.Context, token, unionID string) (string, error) {
	url := fmt.Sprintf("%s/topapi/user/getbyunionid?access_token=%s", dingTalkOAPI, token)
	body, _ := json.Marshal(map[string]string{"unionid": unionID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	var out struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		Result  struct {
			UserID string `json:"userid"`
		} `json:"result"`
	}
	if err := d.doJSON(req, &out); err != nil {
		return "", err
	}
	if out.ErrCode != 0 || out.Result.UserID == "" {
		return "", fmt.Errorf("dingtalk getbyunionid failed: errcode=%d errmsg=%s", out.ErrCode, out.ErrMsg)
	}
	return out.Result.UserID, nil
}

func (d *DingTalk) applyUserDetail(ctx context.Context, token string, p *Profile) error {
	url := fmt.Sprintf("%s/topapi/v2/user/get?access_token=%s", dingTalkOAPI, token)
	body, _ := json.Marshal(map[string]any{"userid": p.UserID, "language": "zh_CN"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	var out struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		Result  struct {
			Name       string  `json:"name"`
			Email      string  `json:"email"`
			Mobile     string  `json:"mobile"`
			DeptIDList []int64 `json:"dept_id_list"`
		} `json:"result"`
	}
	if err := d.doJSON(req, &out); err != nil {
		return err
	}
	if out.ErrCode != 0 {
		return fmt.Errorf("dingtalk user/get failed: errcode=%d errmsg=%s", out.ErrCode, out.ErrMsg)
	}
	if v := strings.TrimSpace(out.Result.Name); v != "" {
		p.Name = v
	}
	if v := strings.TrimSpace(out.Result.Email); v != "" {
		p.Email = v
	}
	if v := strings.TrimSpace(out.Result.Mobile); v != "" && p.Mobile == "" {
		p.Mobile = v
	}
	p.DeptIDs = out.Result.DeptIDList
	return nil
}

// NotifyUser sends a corp work notification (工作通知) to one user via
// asyncsend_v2. Requires the micro-app's AgentId; callers degrade to a log
// line when DINGTALK_AGENT_ID is unset.
func (d *DingTalk) NotifyUser(ctx context.Context, agentID, unionID, text string) error {
	token, err := d.corpAccessToken(ctx)
	if err != nil {
		return err
	}
	userID, err := d.userIDByUnionID(ctx, token, unionID)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/topapi/message/corpconversation/asyncsend_v2?access_token=%s", dingTalkOAPI, token)
	body, _ := json.Marshal(map[string]any{
		"agent_id":    agentID,
		"userid_list": userID,
		"msg": map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": text},
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	var out struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		TaskID  int64  `json:"task_id"`
	}
	if err := d.doJSON(req, &out); err != nil {
		return err
	}
	if out.ErrCode != 0 {
		return fmt.Errorf("dingtalk asyncsend_v2 failed: errcode=%d errmsg=%s", out.ErrCode, out.ErrMsg)
	}
	return nil
}

// NotifyRobotSingle sends a markdown message as the enterprise robot in a
// 1:1 chat with the target user — the message lands in the chat list like a
// real bot conversation instead of the work-notification drawer. robotCode
// is the app's AppKey. Markdown links inside the text are clickable, which
// is how the approval buttons reach DingTalk.
func (d *DingTalk) NotifyRobotSingle(ctx context.Context, robotCode, unionID, title, markdown string) error {
	token, err := d.corpAccessToken(ctx)
	if err != nil {
		return err
	}
	userID, err := d.userIDByUnionID(ctx, token, unionID)
	if err != nil {
		return err
	}

	msgParam, _ := json.Marshal(map[string]string{"title": title, "text": markdown})
	payload, _ := json.Marshal(map[string]any{
		"robotCode": robotCode,
		"userIds":   []string{userID},
		"msgKey":    "sampleMarkdown",
		"msgParam":  string(msgParam),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		dingTalkAPIBase+"/v1.0/robot/oToMessages/batchSend", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)

	var out struct {
		ProcessQueryKey string `json:"processQueryKey"`
		Code            string `json:"code"`
		Message         string `json:"message"`
	}
	if err := d.doJSON(req, &out); err != nil {
		return err
	}
	if out.Code != "" {
		return fmt.Errorf("robot single push failed: code=%s message=%s", out.Code, out.Message)
	}
	return nil
}

// NotifyCard pushes an action_card work notification to one user: the title,
// a markdown body (审批单详情) and up to three URL buttons. This is what the
// review flow sends to the KB reviewer. The API requires both `markdown`
// (full body) and `text` (short preview); errcode 400002 fires if either is
// missing.
func (d *DingTalk) NotifyCard(ctx context.Context, agentID, unionID, title, markdown string, buttons [][2]string) error {
	token, err := d.corpAccessToken(ctx)
	if err != nil {
		return err
	}
	userID, err := d.userIDByUnionID(ctx, token, unionID)
	if err != nil {
		return err
	}

	card := map[string]any{
		"title":           title,
		"text":            PlainText(markdown),
		"markdown":        markdown,
		"btn_orientation": "1",
	}
	switch len(buttons) {
	case 0:
		card["single_title"] = "查看详情"
		card["single_url"] = "https://www.dingtalk.com"
	case 1:
		card["single_title"] = buttons[0][0]
		card["single_url"] = buttons[0][1]
	default:
		btns := make([]map[string]string, 0, len(buttons))
		for _, b := range buttons {
			btns = append(btns, map[string]string{"title": b[0], "action_url": b[1]})
		}
		card["btn_json_list"] = btns
	}

	url := fmt.Sprintf("%s/topapi/message/corpconversation/asyncsend_v2?access_token=%s", dingTalkOAPI, token)
	body, _ := json.Marshal(map[string]any{
		"agent_id":    agentID,
		"userid_list": userID,
		"msg":         map[string]any{"msgtype": "action_card", "action_card": card},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	var out struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		TaskID  int64  `json:"task_id"`
	}
	if err := d.doJSON(req, &out); err != nil {
		return err
	}
	if out.ErrCode != 0 {
		return fmt.Errorf("dingtalk card push failed: errcode=%d errmsg=%s", out.ErrCode, out.ErrMsg)
	}
	return nil
}

// NotifyWebhook broadcasts a markdown message through a custom group robot
// webhook. Read-only visibility: the group sees the approval card, decisions
// still happen via the reviewer's card or the web dialog.
func NotifyWebhook(ctx context.Context, webhook, title string, lines []string) error {
	if webhook == "" {
		return nil
	}
	md := "### " + title + "\n"
	for _, l := range lines {
		md += l + "\n"
	}
	body, _ := json.Marshal(map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]string{
			"title": title,
			"text":  md,
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := sharedHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return err
	}
	var out struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("webhook decode failed: %w (body=%s)", err, Truncate(string(raw), 200))
	}
	if out.ErrCode != 0 {
		return fmt.Errorf("webhook push failed: errcode=%d errmsg=%s", out.ErrCode, out.ErrMsg)
	}
	return nil
}

// sharedHTTPClient backs the webhook call; kept separate from d.client so the
// package-level function needs no receiver.
var sharedHTTPClient = &http.Client{Timeout: 15 * time.Second}

func (d *DingTalk) doJSON(req *http.Request, out any) error {
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("dingtalk read failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("dingtalk http %d: %s", resp.StatusCode, Truncate(string(raw), 300))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("dingtalk decode failed: %w (body=%s)", err, Truncate(string(raw), 300))
	}
	return nil
}

// PlainText strips markdown emphasis and collapses whitespace for the short
// preview (`text`) field of the action_card.
func PlainText(md string) string {
	s := strings.ReplaceAll(md, "**", "")
	s = strings.ReplaceAll(s, "\n\n", "\n")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
