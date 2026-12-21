package main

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

func NewDingTalk(cfg *Config) *DingTalk {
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
		return fmt.Errorf("dingtalk http %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("dingtalk decode failed: %w (body=%s)", err, truncate(string(raw), 300))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
