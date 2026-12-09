# SSHLive

# 定位
```
避免 agent/harness 短时高频反复 SSH 连接触发目标主机风控的通道/执行工具；以 agent 调用为重点。
不是通用远程运维平台、不是跳板机管理面板、不是多租户堡垒机、不是 SSH 配置编辑器。

用户模型
单 OS 用户、用户级 Manager、每用户独立 ~/.sshlive/；安全边界 = OS 用户 + 文件/管道 ACL + 前置反代。

SSH 边界
只调用本机 OpenSSH；只读 .ssh/config、密钥与 Agent；仅公钥；未知主机/密钥变化拒绝；不写回 known_hosts。

形态
单 Go 二进制，内嵌 WebUI；离线可用；三平台；不注册系统服务、不要求 root。

成功标准
agent 一条命令完成冷启动→执行→拿到真实退出码；高频短命令复用同一通道；人工可用 WebUI/CLI 观察、停止、排障
```

# 部署与使用

## 本机单人部署使用

1. **构建**：后端 Go 1.27.3，`go build -o bin/sshlive ./cmd/sshlive`。若改动 `internal/web/frontend/src/**`，先 `cd internal/web/frontend && npm install && npm run build`（产物落 `dist/`，由 Go `go:embed` 内嵌，不要手写 dist）。
2. **启动**：Linux/macOS 执行 `./start.sh`，Windows 执行 `start.bat`；两者按需构建、后台拉起 Manager，有显示器时打开 WebUI。也可直接 `sshlive start -w` 启动并打开 WebUI。
3. **访问**：默认 `http://127.0.0.1:8534`，实际端口取 `~/.sshlive/sshlive.json` 的 `webui-port`。停止统一用 `sshlive shutdown`。
4. **设置密码**：首次**远程**访问需设置密码——shell 用 `sshlive set-passwd`，或按 WebUI 首次设置页提示；修改用 `sshlive change-passwd`。忘记密码没有重置命令：先 `sshlive shutdown`，再手动删除 `~/.sshlive/auth.json`，下次远程访问会重新进入首次设置流程。
5. **常用配置**：编辑 `~/.sshlive/sshlive.json`，常用项见 `docs/nginx-proxy.md` 与 `req.md §5`；字段非法时，普通字段回落默认、安全字段（`trusted_proxies`/`trusted-hosts`/`base_path`/`trusted_proxy_no_token`）拒绝启动。
6. **让 agent 接入**：把本仓库 `AGENTS.md` 的「sshlive 接入」整段复制到 agent 工作目录的 `AGENTS.md`（已有该文件则追加到文末）。内容如下：

### agent.md（复制到使用目录的内容）

## sshlive 接入

用宿主可用的 shell 执行 `sshlive conduit`。agent 只报目标地址和任务信息加命令，命令在远端执行，结果和退出码原样返回。通道由 sshlive 自动管理，agent 不需要关心端口或通道的生命周期。

- **ZCode / Linux / Git Bash**：用 Bash。
- **DeepSeek Harness（Windows 默认 preset）**：用 PowerShell；注意 `$env:ZCODE_SESSION_ID` / `$env:DSH_SESSION_ID` 从环境变量读取，不要写死。

### 申请并执行命令

```bash
cd /a/sshlive && ./bin/sshlive.exe conduit \
  -host <目标IP> -port 22 \
  -agent "<宿主产品名，如 ZCode、DeepSeek Harness>" \
  -task "<任务名：ASCII 短语>" \
  -session "${ZCODE_SESSION_ID:-$DSH_SESSION_ID}" \
  -- <command> [args...]
```

DSH Windows（PowerShell）：

```powershell
$sid = if ($env:ZCODE_SESSION_ID) { $env:ZCODE_SESSION_ID } else { $env:DSH_SESSION_ID }
Set-Location A:\sshlive
.\bin\sshlive.exe conduit -host <目标IP> -port 22 -agent "<宿主产品名>" -task "<ASCII 短语>" -session $sid -- <command> [args...]
```

- `--` 之后是**argv 数组**，本地不经 shell；命令与参数分开写，避免注入。多参数会先做安全引用再交给远端 shell，**跑 shell 脚本仍推荐整条命令作为单个参数**（如 `'echo a; echo b'`）。
- `-task`：可选，纯 ASCII 短语（如 `log-analysis`），4–12 字概括当前命令目的；不要写会话标题或 ID。
- `-session`：Bash 中原样引用 `${ZCODE_SESSION_ID:-$DSH_SESSION_ID}`，PowerShell 中从 `$env:ZCODE_SESSION_ID` / `$env:DSH_SESSION_ID` 读取，**不要替换成字面值**。两者都未设置时为空串：此时每次调用新建通道、不缓冲，**命令结束后通道立即释放**（无会话级复用）。
- **父 agent 派单给子 agent 时禁止指定 `-session` 字面值**（如 `verify-72931983`）或让子 agent "自己编一个"——必须要求子 agent 从自己的环境变量原样读取。ZCode / DSH 子 agent 都独享自己的 session id（`sess_subagent_agent_*` / 子 Session UUID），不继承父 id；写死占位值会让通道归属错乱。这是派单纪律问题，CLI 不做占位检测。
- `-agent`：填宿主产品名，不是模型名或 subagent 名称。
- 退出码：远端命令的退出码原样作为 CLI 退出码；内层 ssh 连接层失败（ssh 自身 255）返回 1。

### 启动兜底已内置，agent 不用探活/启动

`sshlive conduit` 已内置探测与按需启动，agent 只需发上面这一条命令；不需要自己探活、启动或判断状态。命令失败时按"连接/启动失败"处理即可。

### 通道生命周期与释放

- 命令收到退出码后打缓冲时间戳（默认 30s，由 `conduit-buffer-seconds` 配置；agent 无需关心），把返回码流式转给 agent，然后等待同一 `device_key` + `session_id` 的重连；
- 缓冲期内每次重连**清零时间戳**（无限次），不再另占通道（池按 `(device_key, session_id)` 复用）；
- 缓冲期到点仍无同 key 重连 → conduit 自动释放该通道；
- Manager 重启后通道丢失，agent 重发命令即可。

### shutdown 的定位（兜底命令，不是日常流程）

`sshlive shutdown` 是显式、幂等的关停命令，**agent 日常任务不要调用**。它仅在以下场景使用：

- 用户明确要求关闭 sshlive；
- 特殊排查需要干净重启（如配置改动需重载）。

它会中断所有连接/通道；systemd 下 `Restart=on-failure`，手动 shutdown（exit 0）不会被自动拉起，需再次 `sshlive start` 或由用户决定。

**不要**用 `POST /api/tunnels/{id}/stop` 当关通道用——那是设备级停止，会杀掉该主机全部 SSH 连接。

## 多人服务器部署使用

前提：**每个 OS 用户各自运行一个实例、各自 `~/.sshlive/`，用不同域名路由到各自实例**。同主机不同端口会串会话 cookie（cookie 不区分端口），不支持；单域名不同路径可用 `base_path` 隔离。应用内不做多租户账号体系。

1. 为每个用户按「本机单人部署使用」第 1–2 步构建并启动实例，监听回环 `127.0.0.1:8534`（每用户端口可不同）。
2. 编辑各用户 `~/.sshlive/sshlive.json`，至少设置以下字段（完整说明见 `docs/nginx-proxy.md`），改完重启该用户实例：

```json
{
  "api_token": "<该实例专属的静态 token>",
  "listen": "127.0.0.1:8534",
  "trusted-hosts": ["alice.example.com"],
  "auth_enabled": true,
  "trusted_proxies": ["127.0.0.1"],
  "disable_builtin_login": false
}
```

3. **让 agent 接入**：复制 `AGENTS.md` 的「sshlive 接入」整段到 agent 工作目录的 `AGENTS.md`，步骤与内容同「本机单人部署使用」第 6 步。
4. 按下文注册 systemd（让实例崩溃后自动恢复）并配置反向代理与前向认证。

### 注册systemd

在仓库根目录执行 `./reg-systemd.sh`：默认 `--user`（用户级 `~/.config/systemd/user`，无需 root），`--system` 需 root。脚本生成 `sshlive.service`（`WorkingDirectory` 为仓库根目录、`Environment=SSHLIVE_SERVE=1`、`ExecStart` 指向该用户的二进制、`Restart=on-failure`、`RestartSec=3`），执行 `daemon-reload` 并 `enable`，但**不启动**。

启动仍用 `./start.sh` 或 `sshlive start`；停止用 `sshlive shutdown`。注意 systemd 下手动 shutdown（exit 0）不会被自动拉起，需再次 `sshlive start`。

### 配置反向代理与前向认证

按 `docs/nginx-proxy.md` 操作，模板在 `docs/examples/nginx-domain.conf` 与 `nginx-authelia.conf`（只改占位符）：

- nginx 在服务端注入 `Authorization: Bearer <该实例 api_token>`，不下发给浏览器；每实例一个 token，不共用。
- 转发 `Host` / `X-Forwarded-Host` / `X-Forwarded-Proto` / `X-Forwarded-For`；后端据 `X-Forwarded-Proto=https` 给会话 cookie 加 `Secure`。
- SSE 响应已带 `X-Accel-Buffering: no`，一般无需额外 `proxy_buffering off`；`proxy_read_timeout` 取 120s（大于 30s 心跳）。
- 接入 Authelia forward auth 时设 `disable_builtin_login: true`（用户认证交前置验证器，不弹内置登录 Modal），并保持 `auth_enabled: true`；锁定/冷却由 Authelia 承担。
- 极简预设：`reverse_proxy: true` 一键打开代理兼容；`trusted_proxy_no_token: true` 仅对可信代理来源免 token（须配 `trusted_proxies` 或 `reverse_proxy`）；`base_path: "/alice"` 支持单域名路径路由（cookie `Path` 跟随前缀）。

# 命令速查(Cheat Sheet)
```
sshlive
		start [-w [port]]     启动 Manager；带 -w 时顺便打开 WebUI
		shutdown              关停 Manager（带完成确认）
		conduit []            经 conduit 在远端执行命令（流式回传 stdout/stderr，退出码即远端码）

		set-passwd            首次设置 WebUI 密码（仅非回环）
		change-passwd         修改 WebUI 密码

		-v 或 --version       查看 sshlive 版本信息
		-h 或 --help          查看帮助信息
		-l 或 --list-api      打印 HTTP API 列表（TSV，agent 集成入口）
		-b 或 --browse        打开已运行的 WebUI（后端未运行则报错）

		-s 或 --status        单次状态快照输出（不触发启动）
		-p 或 --panel         流式终端监看（Ctrl+C 退出）

```

## 关于`conduit`的补充说明

`conduit` 只支持完整子命令名（无缩写）；其内部 flags 全部仅长形式：`-host` / `-port` / `-agent` / `-task` / `-session` / `-addr`，无单字别名（`-addr` 是代码内覆盖项，help 未列）；`-port` 默认 22。

- `--` 之后是 argv 数组，本地不经 shell；命令与参数分开写避免注入；跑 shell 脚本仍推荐整条命令作为单个参数（如 `'echo a; echo b'`）。
- `-session` 从环境变量读取（Bash 用 `${ZCODE_SESSION_ID:-$DSH_SESSION_ID}`，PowerShell 用 `$env:`），不要写死；两者都未设置时每次调用新建通道、不缓冲，命令结束后通道立即释放。
- `-task` 可选，纯 ASCII 短语，4–12 字概括命令目的；`-agent` 填宿主产品名，不是模型名或 subagent 名。
- 退出码原样透传；内层 ssh 连接层失败（ssh 自身 255）返回 1。
- `sshlive conduit` 内置探测与按需启动，agent 无需探活/启动；`sshlive shutdown` 是兜底命令，不是日常流程。

<a id="design"></a>

## 设计说明

为什么 sshlive 是现在这个形态——单二进制内嵌 WebUI、CLI 与 Manager 经回环 HTTP 分工、以端口绑定实现单实例、`conduit` 本地数据面、沿用 OpenSSH 传输语义，以及认证边界——见 [design-zh.md](design-zh.md)。

固定链接：[https://github.com/NandHyf/SSHLive/blob/master/README-zh.md#design](https://github.com/NandHyf/SSHLive/blob/master/README-zh.md#design)。
