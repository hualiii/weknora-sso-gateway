# weknora-sso-gateway

把钉钉登录接入 WeKnora 的独立网关。**WeKnora 本身不需要任何代码改动**，只通过环境变量接入。

## 它在做什么

WeKnora 内置了标准 OIDC 客户端。这个网关对外假装成一个 OIDC Provider，
内部对接钉钉的 OAuth2 扫码登录，同时反向代理所有其他请求到 WeKnora。

```
浏览器 :8081  →  网关  →  WeKnora 前端 nginx :80  →  app :8080
                  ↓
              钉钉开放平台
```

用户看到的登录页还是 WeKnora 的，只是「使用钉钉登录」按钮会经过网关完成认证。
建号、租户分配、JWT 签发全部由 WeKnora 自己完成。

## 运行

前置：该环境对应的 WeKnora 全栈已在运行（前端 nginx、后端 app）。

```bash
cd /path/to/weknora-sso-gateway
go build -o gw ./cmd/sso-gateway

ENV=local ./run.sh     # 本地环境（默认）
ENV=dev   ./run.sh     # 开发环境
ENV=test  ./run.sh     # 测试环境
```

每个环境读自己的 `.env.<环境名>`，数据写自己的 `data/<环境名>/`。
切换环境只改 `ENV` 这个变量，**不需要改代码**。

首次启动会在 `data/<环境名>/` 生成三个文件：

- `id_rsa.pem` — id_token 签名密钥，**不要删**，删了已签发的 token 会失效
- `state.key` — state 签名密钥
- `identities.json` — unionId → 邮箱的首次绑定记录，**不要删**，删了可能重复建号

> 这三份文件按环境隔离。**不要把某个环境的 `data/` 复制到另一个环境**，
> 否则旧 token 会在新环境生效、unionId 绑定关系也会串。

## 目录结构

```
cmd/sso-gateway/          入口 main.go（进程启动、装配、启动日志）
internal/
  config/                 环境变量配置（LoadConfig）
  dingtalk/               钉钉客户端（认证、通讯录、工作通知/机器人/卡片）
  auth/                   授权码/令牌存储（Store）、id_token 签名器（Signer）、会话凭证
  reviewstore/            审核条目持久化（JSON 元数据 + 上传 spool 文件）
  creds/                  上游 token 捕获存储（登录/回调/刷新流量被动采集）
  server/                 HTTP 网关本体：OIDC 端点、反向代理、审核流程、页面
```

依赖方向：server → auth / reviewstore / creds / dingtalk / config；
reviewstore 仅依赖 auth（随机 ID 生成）；config、auth 为叶子包。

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

每个环境一个文件：`.env.local` / `.env.dev` / `.env.test`。
新建环境直接 `cp .env.example .env.<名字>` 再改值。关键项：

| 变量 | 说明 |
|---|---|
| `GATEWAY_ADDR` | 网关监听端口，避开 WeKnora 的 80/8080 |
| `PUBLIC_BASE_URL` | 浏览器看到的地址，必须与钉钉后台登记的回调一致 |
| `INTERNAL_BASE_URL` | WeKnora 服务端回调网关用的地址。跨机部署填宿主机 IP |
| `UPSTREAM` | 上游地址，指向 WeKnora 前端 nginx |
| `CLIENT_ID` / `CLIENT_SECRET` | 必须与 WeKnora 的 `OIDC_AUTH_CLIENT_ID` / `CLIENT_SECRET` 一致 |
| `DINGTALK_SYNC_PROFILE` | 是否走通讯录补全真实邮箱，需 `Contact.User.Read` 权限 |
| `LOCAL_LOGIN_ALLOWLIST` | 仍可用密码登录的账号，逗号分隔。留空则完全不拦截 |
| `HIDE_PASSWORD_FORM` | 注入 CSS 隐藏密码表单 |
| `DATA_DIR` | 数据目录，留空则用 `./data/<环境名>` |

`.env.*` 含钉钉 AppSecret 与 OIDC client secret，已在 `.gitignore` 排除，
只提交 `.env.example`。

## 本地测试用模拟身份

跳过钉钉，验证整条链路是否通畅：

```bash
ENV=local MOCK_USER='union_test|test@example.com|测试用户' ./run.sh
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
- **`upstream unavailable`** — WeKnora 前端没在 80 跑，或 `UPSTREAM` 配错。
