# nginx / Authelia 反向代理接入（域名路由方案）

> 对应 ADR-0038（信任模型）、ADR-0064（域名路由反代兼容）、req.md §14.4 B。
> 适用前提：**每个 OS 用户各自运行一个 sshlive 实例、各自 `~/.sshlive/`，用不同域名路由到各自实例**。边界仍是 OS 用户级，不引入应用内多租户。

## 为什么用域名路由

| 路由方式 | 锁 | 后端状态 | 会话 cookie |
|---|---|---|---|
| 不同域名（推荐） | 各实例 `auth.json` 独立 | 各进程独立 | 域名隔离，不串 |
| 同主机不同端口 | 独立 | 独立 | **会串**（cookie 不区分端口，同名 `sshlive_session` 互相覆盖） |
| 同域名不同路径（ADR-0066 已支持） | 独立 | 独立 | **不串**：`base_path` 把会话 cookie 的 `Path` 收敛到各自前缀，前端 API 基址随 `window.__SSHLIVE_BASE__` 注入，不再硬编码 `/api` |

本方案覆盖域名路由与单域名路径路由两种形态（配置见第五节）。锁定与后端状态本来就是按实例隔离的，反代不参与；这套配置解决的是「代理到后端有令牌、HTTPS cookie 正确、SSE 不被缓冲、用户认证可交给 Authelia」。

## 一、每个实例的配置

在每个用户的 `~/.sshlive/sshlive.json` 中设置（缺省字段保持默认）：

```json
{
  "api_token": "<该实例专属的静态 token>",
  "listen": "127.0.0.1:8534",
  "webui-port": 8534,
  "trusted-hosts": ["alice.example.com"],
  "auth_enabled": true,
  "trusted_proxies": ["127.0.0.1"],
  "disable_builtin_login": false
}
```

字段说明（ADR-0064）：

- `api_token`：**每实例一个**。nginx 注入哪个 token，请求就落到哪个实例；不要多个实例共用。首次启动若为空会自动生成并回写，之后固定。
- `trusted-hosts`：允许访问的代理域名，加入 D1 Host/Origin 白名单。可填多个（最多 64 条，不支持通配符）。
- `auth_enabled`：开启后**回环监听也校验** `Authorization: Bearer <api_token>`。不开则 nginx 注入的 token 会被 `!loopbackListen()` 跳过，形同虚设。
- `trusted_proxies`：只有来源 IP 在此列表（支持 IP 或 CIDR）时才采纳 `X-Forwarded-Host` / `X-Forwarded-Proto`。默认空 = 不信任任何转发头，避免外部伪造绕过白名单。nginx 与 sshlive 同机时填 `127.0.0.1`。
- `disable_builtin_login`：前向密码开关。`true` = 关闭内置密码登录、不再签发会话 cookie，用户认证完全交给 Authelia/前置验证器；此时必须保持 `auth_enabled: true`。`false`（默认）= 保留内置登录，token 与 cookie 二选一即可通过。

改完配置需重启该用户的实例。

## 二、nginx 基础配置（无 Authelia）

```nginx
server {
    listen 443 ssl;
    server_name alice.example.com;

    ssl_certificate     /etc/letsencrypt/live/alice.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/alice.example.com/privkey.pem;

    location / {
        # 每个实例注入各自的静态 token
        proxy_set_header Authorization "Bearer <alice 实例的 api_token>";
        proxy_set_header Host              $host;
        proxy_set_header X-Forwarded-Host  $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header X-Real-IP         $remote_addr;

        proxy_pass http://127.0.0.1:8534;
    }
}
```

要点：

- `Authorization` 必须由 nginx **在服务端注入**，不要下发给浏览器；浏览器侧不需要知道 token。
- `X-Forwarded-Proto` 为 https 时，后端下发的 `sshlive_session` 才带 `Secure`（`effectiveSecure()` 依此判定，而不是 `r.TLS`——反代终止 TLS 后 `r.TLS` 为 nil）。
- SSE 响应已由后端返回 `X-Accel-Buffering: no`，nginx 不会缓冲事件流；一般无需额外设置 `proxy_buffering off`。
- `X-Forwarded-For` 仅作信息保留，当前不用于鉴权。

第二个用户再加一个 `server_name bob.example.com` 的 server 块，`proxy_pass` 指向该用户实例的端口、注入该实例的 token 即可。两实例互不感知。

## 三、接入 Authelia forward auth

把用户认证交给 Authelia 时，在 `location /` 前置校验，并把内置登录关掉：

```nginx
server {
    listen 443 ssl;
    server_name alice.example.com;
    include /etc/nginx/authelia.conf;   # 其中定义 authelia_auth 的 internal location

    location / {
        auth_request /authelia;
        auth_request_set $user   $upstream_http_x_authelia_username;
        auth_request_set $groups $upstream_http_x_authelia_groups;
        error_page 401 =302 https://$host/auth/?rd=$scheme://$host$request_uri;

        proxy_set_header Remote-User  $user;
        proxy_set_header Remote-Groups $groups;

        proxy_set_header Authorization "Bearer <alice 实例的 api_token>";
        proxy_set_header Host              $host;
        proxy_set_header X-Forwarded-Host  $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;

        proxy_pass http://127.0.0.1:8534;
    }
}
```

对应实例配置改为：

```json
{
  "auth_enabled": true,
  "trusted_proxies": ["127.0.0.1"],
  "trusted-hosts": ["alice.example.com"],
  "disable_builtin_login": true
}
```

此时：

- 用户看不到 sshlive 的登录 Modal（`auth/status` 返回 `delegated: true`，前端跳过门禁），登录界面由 Authelia 提供。
- sshlive 对每个 API 请求仍校验 nginx 注入的静态 token。
- 锁定/冷却不再由 sshlive 处理（内置登录已关），由 Authelia 自己的策略承担；每个实例的 `auth.json` 仍保留但不再参与登录认证。

## 四、验证清单

1. 直接访问 `http://127.0.0.1:8534/api/health`：未开 `auth_enabled` 时应可访问；开启后应返回 401（缺 token）。
2. 经域名访问 `https://alice.example.com/`：能打开 WebUI，浏览器 DevTools 中看不到静态 token。
3. 检查 `Set-Cookie`：`sshlive_session=...; Path=/; Secure; HttpOnly; SameSite=Strict`。
4. SSE：`/api/stream` 响应头含 `X-Accel-Buffering: no`，事件持续到达不被缓冲。
5. 用 alice 的域名登录后，用同一浏览器访问 bob 的域名：不会携带 alice 的 cookie，需要重新认证。
6. 故意连续输错密码 3 次：Web 登录被锁，显示「已锁定，请于 HH:MM:SS 后重试」（仅内置登录开启时适用）；shell `sshlive change-passwd` 改密不接锁（ADR-0068），旧密码错误只报「当前密码错误」。

## 五、极简配置（ADR-0065/0066 已实现）

直接用 `docs/examples/nginx-domain.conf` 或 `nginx-authelia.conf` 模板，只改占位符。实例侧可用三个新字段把手工配置收敛到最少：

- `reverse_proxy: true`：一键预设，等价于 `auth_enabled=true` + 信任回环代理 + 采纳 `X-Forwarded-*` + Secure cookie；`trusted-hosts` 在可信代理下由 `X-Forwarded-Host` **自动学习**，不用再手填域名。
- `disable_builtin_login: true`：前向密码开关，用户认证全交 Authelia；前端据 `auth/status.delegated` 跳过登录 Modal。
- `trusted_proxy_no_token: true`：仅对可信代理来源免 token，省掉把每实例 token 抄进 nginx；非可信来源仍强制 token。必须同时有 `trusted_proxies` 或 `reverse_proxy`，否则拒绝启动。
- `base_path: "/alice"`：单域名路径路由。nginx 用 `location /alice/ { proxy_pass http://127.0.0.1:<PORT>/; }` 剥前缀；后端在 index.html 注入 `window.__SSHLIVE_BASE__` 并把静态资源 URL 加前缀，会话 cookie `Path` 同步设为 `/alice`，前端所有 `/api` 请求自动加前缀。后端路由表不变。

**时间关系**：后端心跳固定 30s（`scheduler.go:43`），前端 1 个周期无推送转橙、3 个转红；nginx 的 `proxy_read_timeout` 必须大于心跳间隔，模板取 120s（约 4 个心跳余量）。SSE 响应头已带 `X-Accel-Buffering: no`。心跳转发时调用 `sched.Activity()` 续命，若 `idle-timeout > 0`，反代误掐 SSE 会间接导致 Manager 空闲退出；默认 `-1` 不受影响。锁定 2min/10min 属 `auth.json` 的密码失败计数，与上述网络时间无关。

## 六、明确不支持

- 同主机**不同端口**的路由隔离（cookie 不区分端口，同名 `sshlive_session` 会互相覆盖）；请用不同域名或单域名不同路径（`base_path`）。
- 应用内多租户账号体系（ADR-0027/ADR-0060 明确排除）；隔离边界仍是 OS 用户 + 独立实例。
- 内嵌 nginx 组件（ADR-0027 排除，保持单二进制交付）。
- conduit 数据面加应用 token（ADR-0038：只做 OS 权限/ACL）；本轮仅对 HTTP 面新增可选免 token 模式（ADR-0066）。
