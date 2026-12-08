# weknora-sso-gateway

把钉钉登录接入 WeKnora 的独立网关。**WeKnora 本身不需要任何代码改动**，只通过环境变量接入。

## 它在做什么

WeKnora 内置了标准 OIDC 客户端。这个网关对外假装成一个 OIDC Provider，
内部对接钉钉的 OAuth2 扫码登录，同时反向代理所有其他请求到 WeKnora。

```
浏览器 :8080  →  网关  →  WeKnora :8081
                  ↓
              钉钉开放平台
```

用户看到的登录页还是 WeKnora 的，只是「使用钉钉登录」按钮会经过网关完成认证。
建号、租户分配、JWT 签发全部由 WeKnora 自己完成。

## 运行

前置：WeKnora 已在 8081 运行。

```bash
cd /Users/qhl/Desktop/weknora-sso-gateway
go build -o gw .
./run.sh
```

首次启动会在 `data/` 生成两个文件：

- `id_rsa.pem` — id_token 签名密钥，**不要删**，删了已签发的 token 会失效
- `state.key` — state 签名密钥
- `identities.json` — unionId → 邮箱的首次绑定记录，**不要删**，删了可能重复建号

## 端点

| 路径 | 用途 |
|---|---|
| `/.well-known/openid-configuration` | OIDC 发现文档 |
| `/sso/authorize` | 收 WeKnora 的授权请求，转钉钉 |
| `/sso/callback` | 接钉钉回调，发一次性 code 回 WeKnora |
| `/sso/token` | code 换 access_token + id_token |
| `/sso/userinfo` | 返回 sub / email / name |
| `/sso/jwks.json` | 签名公钥 |
| `/sso/health` | 健康检查 |
| 其余全部 | 反向代理到 WeKnora |

## 配置

全部在 `.env.gateway`。关键项：

| 变量 | 说明 |
|---|---|
| `PUBLIC_BASE_URL` | 浏览器看到的地址，必须与钉钉后台登记的回调域名一致 |
| `INTERNAL_BASE_URL` | WeKnora 服务端调 token/userinfo 用的地址，指向网关本机 |
| `CLIENT_ID` / `CLIENT_SECRET` | 必须与 WeKnora 的 `OIDC_AUTH_CLIENT_ID` / `CLIENT_SECRET` 一致 |
| `DINGTALK_SYNC_PROFILE` | 是否走通讯录补全真实邮箱，需 `Contact.User.Read` 权限 |
| `LOCAL_LOGIN_ALLOWLIST` | 仍可用密码登录的账号，逗号分隔。留空则完全不拦截 |
| `HIDE_PASSWORD_FORM` | 注入 CSS 隐藏密码表单 |

## 本地测试用模拟身份

跳过钉钉，验证整条链路是否通畅：

```bash
MOCK_USER='union_test|test@example.com|测试用户' ./run.sh
```

任何扫码都会解析成这个身份，不消耗钉钉配额。

## 排错

看网关日志：

```bash
tail -f /tmp/sso-gateway.log
```

常见问题：

- **`invalid state`** — 浏览器中途换了 hostname（`localhost` ↔ `127.0.0.1`），cookie 读不到。全程用一个。
- **`profile_failed`** — 钉钉换 token 或取用户信息失败，日志里会有 errcode。
- **登录成功但进了空租户** — WeKnora 的 `auth.default_tenant_mode` 是 `create_personal`，
  每个新用户会建独立租户。团队共享需要额外处理。
- **`upstream unavailable`** — WeKnora 没在 8081 跑，或端口配错。
