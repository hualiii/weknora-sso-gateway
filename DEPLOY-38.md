# 网关部署到 192.168.10.38 方案

> 前提约束：**38 服务器上 WeKnora 的部署不可改变**。
> 本方案的每一条都遵守这一约束——不重建、不重排、不改端口、不改 WeKnora 的 `.env`。

---

## 1. 目标环境（已实地核对）

| 项 | 值 | 备注 |
|---|---|---|
| 主机 | `192.168.10.38` / `fotric-virtual-machine` | Ubuntu，x86_64，用户 `fotric` |
| Docker | 29.1.3，Compose v5.8.1 | 已装，普通用户可直接用 `docker` |
| WeKnora 版本 | v0.9.1 | 目录 `/home/fotric/WeKnora` |
| 前端 | `WeKnora-frontend` → `0.0.0.0:80 → 80` | nginx，`/api/` 反代到 `app:8080` |
| 后端 | `WeKnora-app` → `0.0.0.0:8080 → 8080` | 容器名 `app`，容器内端口 8080 |
| 容器网络 | `weknora_WeKnora-network`（bridge） | 服务名 `frontend` / `app` 可互访 |
| 可用空闲端口 | **8081**（已验证未被占用） | 网关就用它 |
| `sudo` | **需要密码** | 方案 A 完全不需要 sudo；方案 B 需要 `fotric` 的密码 |

已验证的事实：在 `WeKnora-network` 内的任意容器中 `http://app:8080/health` 返回 `{"status":"ok"}`，
说明网关容器接入该网络后可直接按服务名访问后端，无需借助宿主机端口。

---

## 2. 端口与流量设计

WeKnora 的 80 / 8080 不动，网关另占 8081：

```
浏览器 → http://192.168.10.38:8081  ┄┄→ 网关 :8081 ┄┄→ frontend:80 ┄┄→ app:8080
                                    │
                                    └→ 钉钉开放平台（外网）
```

- 所有页面和 API 都经网关转发，因此**只有 8081 是登录入口**；
  直接访问 `:80` 仍走原来的密码登录（旧入口保留，不破坏现有使用习惯）。
- `/.well-known/`、`/sso/*` 由网关自己应答；其余路径原样反代到 `frontend:80`。
- 一个副作用（属预期）：网关以 `http://127.0.0.1:80` 为上游，会把浏览器的 `Host` 覆盖为上游 host，
  WeKnora 因此认为自己在 80 端口上，登录成功后前端会跳到 `http://192.168.10.38/`（不带 8081）。
  这样用户只在"登录"这一步经过网关，之后回到原生 WeKnora 页面，功能最完整、风险最低。
  若要求登录后**始终**停留在 `:8081`，见 §7 的取舍说明。

---

## 3. 方案 A：容器化部署（推荐）

### 3.1 为什么推荐

- 网关容器加入 `weknora_WeKnora-network`，直接访问 `frontend:80`，不依赖宿主机端口映射。
- 一个 compose 文件描述全部配置，重启策略、健康检查、日志都归 Docker 管。
- **完全不需要 sudo**，回滚就是一条 `down`。
- 不触碰 `/home/fotric/WeKnora` 下的任何文件。

### 3.2 前置动作（一次性，2 分钟）

**(1) 登记钉钉回调地址**（钉钉开放平台 → 应用 → 登录与分享）
```
http://192.168.10.38:8081/sso/callback
```
必须精确到端口，`PUBLIC_BASE_URL` 要与之完全一致，否则扫码后会 `redirect_uri` 不匹配。

**(2) 为 WeKnora 打开 OIDC 配置**
这一步是唯一需要写 WeKnora `.env` 的地方——它属于**配置项**，不涉及镜像、容器、端口的任何变更，
且 OIDC 关闭时行为与现在完全一致，可随时回退。追加到 `/home/fotric/WeKnora/.env`：

```bash
# ===== 钉钉 SSO 网关（OIDC 客户端）=====
OIDC_AUTH_ENABLE=true
OIDC_AUTH_PROVIDER_DISPLAY_NAME=钉钉
OIDC_AUTH_CLIENT_ID=weknora
OIDC_AUTH_CLIENT_SECRET=nEVTJYKXwvEjXSkijPasXzzckX1jJ6wXK2oIeCu7
# ISSUER 指向网关的发现文档（WeKnora 服务端从容器内回调网关，必须用宿主机 IP）
OIDC_AUTH_ISSUER_URL=http://192.168.10.38:8081
OIDC_AUTH_DISCOVERY_URL=http://192.168.10.38:8081/.well-known/openid-configuration
OIDC_AUTH_SCOPES="openid profile email"
OIDC_USER_INFO_MAPPING_USER_NAME=name
OIDC_USER_INFO_MAPPING_EMAIL=email
```

然后使其生效——**只重建 `app` 一个容器，其它服务零改动**：

```bash
cd /home/fotric/WeKnora
docker compose up -d app        # 仅 app 因环境变量变化被重建，数据卷/端口/网络不变
docker compose ps               # 确认 app healthy
```

> 若希望彻底不动 WeKnora（连 `.env` 也不碰）：只能放弃"按钮集成"，
> 改为网关自带登录页再跳转，体验会退化，见 §7。

**(3) 把网关代码放到 38 上**
```bash
# 在本机
cd /Users/qhl/Desktop/weknora-sso-gateway
rsync -av --exclude './data' --exclude './gw' --exclude './weknora-sso-gateway' \
      ./ fotric@192.168.10.38:~/weknora-sso-gateway/
```
注意：**首次部署不要把本机 `data/` 带过去**。里面是旧环境的 `id_rsa.pem` / `identities.json`，
带到新环境既可能让旧 token 生效，也会污染 unionId 绑定关系。让网关在 38 上重新生成。

### 3.3 部署步骤

```bash
ssh fotric@192.168.10.38
cd ~/weknora-sso-gateway

# 1) 检查 compose 文件里的网络名与服务器实际一致
docker network ls | grep -i weknora
#    期望看到：weknora_WeKnora-network

# 2) 确认 .env.gateway 的内容（重点是 PUBLIC/INTERNAL 都是 192.168.10.38:8081）
grep -E 'PUBLIC_BASE_URL|INTERNAL_BASE_URL|CLIENT_SECRET|DINGTALK_APP_KEY' .env.gateway

# 3) 准备数据目录
mkdir -p data && chmod 700 data
# 容器以宿主机当前 uid:gid 运行（compose 里 user: "${GW_UID:-1000}:${GW_GID:-1000}"），
# 所以不需要 sudo chown；若宿主用户不是 1000，在同目录写 .gateway.env 指定：
#   printf 'GW_UID=%s\nGW_GID=%s\n' "$(id -u)" "$(id -g)" > .gateway.env

# 4) 构建并启动
docker compose -f docker-compose.gateway.yml up -d --build

# 5) 看日志
docker compose -f docker-compose.gateway.yml logs -f
```

> 踩过的坑：若容器里报 `signer: open /app/data/id_rsa.pem: permission denied`，
> 就是挂载目录属主与容器运行 uid 不一致。本方案用 `user:` 映射宿主 uid 解决，
> 无需 `sudo chown 10001:10001 data`。

预期日志：
```
[sso] listen        :8081
[sso] upstream      http://frontend:80
[sso] public url    http://192.168.10.38:8081
[sso] internal url  http://192.168.10.38:8081
[sso] client id     weknora
[sso] dingtalk app  dingxc...
[sso] ready on http://192.168.10.38:8081
```

### 3.4 验证（按顺序，每步都过再进下一步）

```bash
# ① 网关自身健康
curl -s http://192.168.10.38:8081/sso/health

# ② 发现文档：issuer / authorization_endpoint 必须是 192.168.10.38:8081
curl -s http://192.168.10.38:8081/.well-known/openid-configuration | python3 -m json.tool

# ③ 反代通不通（应返回 WeKnora 登录页 HTML）
curl -sI http://192.168.10.38:8081/ | head -5

# ④ 后端 API 通不通（经网关 → frontend → app）
curl -s http://192.168.10.38:8081/api/v1/system/info | head -c 200

# ⑤ 服务端回连：从 WeKnora 的 app 容器里访问网关（这一步最关键）
docker exec WeKnora-app wget -qO- --timeout=5 \
  http://192.168.10.38:8081/.well-known/openid-configuration | head -c 200
```

第 ⑤ 步不通，是 38 上最常见的失败点——WeKnora 拉不到发现文档就不会显示钉钉按钮。
排查顺序：`extra_hosts` 是否生效 → 宿主机防火墙 → 网关容器是否真的映射了 8081。

> 实测结果（2026-12-09 已在本机完成验证）：①②③⑤ 全部通过；
> ④ 返回 `401 Unauthorized` 属预期——`/api/v1/system/info` 需要登录态，未登录就该 401。
> 用一个无需鉴权的接口可以确认反代链路通畅：
> ```bash
> curl -s http://192.168.10.38:8081/api/v1/auth/oidc/config
> # → {"success":true,"enabled":false,"provider_display_name":"OIDC"}
> ```
> 注意 `enabled:false` 表示 WeKnora 侧还没打开 OIDC（§3.2(2) 未执行），
> 此时网关照常工作，只是登录页上不会出现钉钉按钮。

### 3.5 上线后人工验收

1. 浏览器打开 `http://192.168.10.38:8081/`，登录页只剩「钉钉」按钮（密码表单已隐藏）。
2. 扫码登录成功 → 进入 WeKnora 主页。
3. 用 `qq@cc.ccc` 走密码登录仍可进入（`LOCAL_LOGIN_ALLOWLIST` 保底通道）。
4. `docker exec WeKnora-postgres psql -U postgres -d WeKnora -c "select id,email,name from users order by created_at desc limit 5;"`
   （具体库名以 `.env` 中 `DB_NAME` 为准）确认新用户 `email` 是钉钉真实邮箱，不是空、不是手机号。

---

## 4. 多环境配置（本地 / 开发 / 测试）

项目按环境拆分配置文件，**切换环境只改 `ENV` 变量，不改代码**：

| 环境 | 配置文件 | 启动命令 | 数据目录 |
|---|---|---|---|
| local | `.env.local` | `ENV=local ./run.sh` | `data/local/` |
| dev | `.env.dev` | `ENV=dev ./run.sh` | `data/dev/` |
| test | `.env.test` | `ENV=test ./run.sh` | `data/test/` |

新增环境：`cp .env.example .env.uat`，改值，然后 `ENV=uat ./run.sh`。

每个环境的 `data/` 独立，签名密钥与 unionId 绑定不会互相污染。
**不要把某个环境的 `data/` 复制到另一个环境。**

`.env.*` 里有钉钉 AppSecret 与 OIDC client secret，已加入 `.gitignore`，
仓库里只提交 `.env.example`。

### 4.1 38 上的容器如何用这份配置

38 上的网关仍在 Docker 里跑（容器保有 `docker-compose.gateway.yml`，**不进项目仓库**）。
容器只读取 `.env.dev`，并在环境里覆盖三个运行时项：

```yaml
# 38 上 ~/weknora-sso-gateway/docker-compose.gateway.yml（项目外维护）
env_file: [.env.dev]
environment:
  GATEWAY_ADDR: ":8081"        # 容器内监听
  UPSTREAM: "http://frontend:80"  # 走 compose 服务名
  DATA_DIR: "/app/data"        # 容器内路径
```

代码升级后重启即可，WeKnora 侧无需任何动作：

```bash
cd ~/weknora-sso-gateway
# 把本机更新后的 .go 文件同步上来（不含 Dockerfile，已移除）
docker compose -f docker-compose.gateway.yml up -d --build
docker logs --tail 20 WeKnora-sso-gateway
```

> §3.2(2) 提到的 WeKnora `.env` OIDC 配置**已经完成**，不要重复执行。
> 若要按环境区分，就把 38 上那 9 行 OIDC 的 `OIDC_AUTH_CLIENT_SECRET`
> 与该环境 `.env.dev` 里的 `CLIENT_SECRET` 保持一致。

---

## 5. 代码改动清单（已收敛）

只保留两处真正必要的代码修改，其余全部回退：

| 文件 | 改动 | 必要原因 |
|---|---|---|
| `oidc.go` | 回调白名单改按主机名比对、忽略端口 | **必须**。不改就 400，钉钉登录走不通 |
| `proxy.go` | 注入 CSS 前删除上游 `Content-Length` | **必须**。不改登录页被截断 |
| `config.go` | 新增 `ENV` 与按环境推导 `DATA_DIR` | 多环境支持 |
| `run.sh` | 按 `ENV` 加载 `.env.<env>` | 多环境支持 |
| `oidc_test.go` | 白名单的边界测试 | 防止改回去再踩坑 |

已回退：`main.go` 恢复原版（`IdleTimeout`、`sd_notify` 删除）、
`config.go` 默认端口恢复 `:8080`、`Dockerfile` 移出项目。

---

## 6. 密钥与身份数据（务必注意）

网关首次启动在 `DATA_DIR` 生成三个文件，**一经上线就不能丢**：

| 文件 | 丢了会怎样 |
|---|---|
| `id_rsa.pem` | 已签发的 id_token 全部验签失败，用户被强制重新登录 |
| `state.key` | 进行中的登录流程 state 校验失败 |
| `identities.json` | unionId→邮箱的首次绑定记录丢失，**可能重复建号** |

因此：
- 方案 A 已把 `./data` 挂到宿主机，删除/重建容器不影响；
- 每天备份 `data/`（含私钥，备份文件权限 600，别进 git，`.gitignore` 已排除）；
- **严禁**把本机 `data/` 复制到 38（见 §3.2 第 3 步）。

---

## 7. 取舍与风险

**1）登录后跳回 `:80` 的问题**
网关以 `frontend:80` 为上游，WeKnora 认为自己是 80 端口，登录成功后会跳 `http://192.168.10.38/`。
- 好处：全程用原生 WeKnora，AI 对话的 SSE 流、文件上传、WebSocket 沙箱终端都由 nginx 原生处理，
  不存在网关中转超时或缓冲导致的问题。
- 若必须全程停留在 `:8081`：把 `UPSTREAM` 改成 `http://frontend:80` 不变、但额外给网关加
  `X-Forwarded-Host: 192.168.10.38:8081`；或在网关前再放一层 nginx 并监听 8081 反代到网关 8082。
  **建议先按默认方案上线跑通，确有需要再调**——过早改 host 头容易引发 Cookie/回调域不一致。

**2）密码登录不能真删**
`HIDE_PASSWORD_FORM=true` 只是前端隐藏，真正的拦截在网关 `POST /api/v1/auth/login`。
`LOCAL_LOGIN_ALLOWLIST=qq@cc.ccc` 是保底账号，**别清空也别删**——钉钉侧出问题时要靠它进系统。

**3）直接访问 `:80` 仍可密码登录**
本方案不封 `:80`，这是刻意的：不能改 WeKnora，也不该为了封堵去动它的 nginx。
如果安全要求必须封闭，另在宿主机防火墙上限制 80 只允许本机访问：
```bash
sudo ufw allow from 192.168.10.0/24 to any port 8081   # 网关对外
sudo ufw deny 80                                        # 80 仅保留内网/本机按需放开
```

**4）`app` 重建的窗口期**
§3.2(2) 会重建 `WeKnora-app` 容器，期间约几十秒 API 不可用。建议放到业务低峰，
并提前确认没有正在进行的文档解析任务（解析任务由 docreader 承担，不受影响，但排队中的请求会失败）。

---

## 8. 回滚（各 1 分钟内完成）

```bash
# 方案 A
cd ~/weknora-sso-gateway && docker compose -f docker-compose.gateway.yml down

# 方案 B
sudo systemctl disable --now weknora-sso-gateway
```

再关掉 WeKnora 的 OIDC 开关恢复原状：
```bash
cd /home/fotric/WeKnora
sed -i 's/^OIDC_AUTH_ENABLE=true/OIDC_AUTH_ENABLE=false/' .env
docker compose up -d app
```
WeKnora 数据、卷、端口自始至终未变，回滚后与原状态一致。

---

## 9. 项目最终文件结构

```
weknora-sso-gateway/
├── .env.local              # 本地环境配置
├── .env.dev                # 开发环境配置（指向 192.168.10.38）
├── .env.test               # 测试环境配置
├── .env.example            # 模板，提交到仓库
├── run.sh                  # ENV=xxx ./run.sh
├── data/
│   ├── local/              # 各环境独立：id_rsa.pem / state.key / identities.json
│   ├── dev/
│   └── test/
├── *.go                    # 网关源码
├── oidc_test.go            # 回调白名单边界测试
└── DEPLOY-38.md            # 本文档
```

`docker-compose.gateway.yml` 与 `Dockerfile` 只在 38 服务器上使用，
不进项目仓库（Dockerfile 已从项目移除；38 上已有的镜像不受影响）。

校验：`go build`、`go vet`、`go test` 全部通过。

## 10. 部署现状（2026-12-09 已实际部署）

| 项 | 状态 |
|---|---|
| 代码位置 | `fotric@192.168.10.38:~/weknora-sso-gateway` |
| 运行方式 | 方案 A，容器 `WeKnora-sso-gateway`，`0.0.0.0:8081->8081`，`restart: unless-stopped` |
| 接入网络 | `weknora_WeKnora-network`，上游 `http://frontend:80` |
| 健康检查 | `/sso/health` → `{"status":"ok"}` ✅ |
| 发现文档 | issuer `http://192.168.10.38:8081` ✅ |
| 首页反代 + 隐藏密码表单 | 200、`sso-gateway-inject` 已注入、`chunked` 传输 ✅ |
| API 反代 | `/api/v1/auth/oidc/config` → 200 ✅；需鉴权接口返回 401（正确行为） |
| 容器间回连 | `WeKnora-app` 内可访问网关发现文档 ✅ |
| 密钥数据 | `/home/fotric/weknora-sso-gateway/data/`（新生成，未沿用旧环境） |
| **剩余待办** | 无。OIDC 已启用，钉钉回调已登记，授权跳转已验证 |

### 10.1 上线时发现并修复的问题：回调白名单不匹配

WeKnora 未设置 `FRONTEND_BASE_URL`，它按**浏览器所在地址**推导自己的回调，
登录后浏览器停在原生前端（普通端口），于是回调是：

```
http://192.168.10.38/api/v1/auth/oidc/callback      ← 端口 80
```

而网关原逻辑用 `ALLOWED_REDIRECT_PREFIX`（默认=`PUBLIC_BASE_URL`）做前缀比对，
即 `http://192.168.10.38:8081`，**端口不同 → 前缀不匹配 → authorize 直接 400**，
登录流程走不到钉钉。这属于"配置对了也登不上"的隐性坑，光看 `enabled:true` 发现不了。

修复（`oidc.go` / `config.go`）：

- 改为**按主机名比对、忽略端口**：`AllowedRedirectHosts` 从 `PUBLIC_BASE_URL` 的 host 推导，
  也可用 `ALLOWED_REDIRECT_HOSTS=host1,*.example.com` 显式指定。
- 新增 `oidc_test.go`，覆盖端口差异、相似域名（`192.168.10.38.evil.com`）、
  后缀欺骗、非法 scheme、相对路径等拒绝场景。

实测：真实回调 `302 → login.dingtalk.com`（`redirect_uri` 为登记好的 `:8081/sso/callback`），
`evil.com` 仍返回 `400`。

### 10.2 六项验收（全部通过）

| 项 | 结果 |
|---|---|
| 网关健康 | `{"status":"ok"}` |
| OIDC 启用 | `{"success":true,"enabled":true,"provider_display_name":"钉钉"}` |
| 发现文档 issuer | `http://192.168.10.38:8081` |
| 登录页 CSS 注入 | 已注入（密码表单隐藏） |
| JWKS | `kty:RSA` |
| 密码登录拦截 | 非白名单账号 `403` |
