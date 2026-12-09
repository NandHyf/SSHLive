[简体中文]()

# SSHLive

## Positioning

```
A channel/execution tool that prevents agent/harness short-interval, high-frequency SSH reconnects from triggering target-host risk controls; agent invocation is the focus.
Not a general remote-ops platform, not a jump-host management panel, not a multi-tenant bastion, not an SSH config editor.

User model
Single OS user, user-level Manager, one independent ~/.sshlive/ per user; security boundary = OS user + file/pipe ACL + upstream reverse proxy.

SSH boundary
Calls only the local OpenSSH; reads .ssh/config, keys and Agent read-only; public key only; rejects unknown hosts / changed keys; never writes back to known_hosts.

Form
Single Go binary with embedded WebUI; works offline; three platforms; does not register a system service, does not require root.

Success criteria
One agent command completes cold start → execution → real exit code; high-frequency short commands reuse the same channel; humans can observe, stop and troubleshoot via WebUI/CLI.
```

## Deployment and usage

### Single-user local deployment

1. **Build**: backend Go 1.27.3, `go build -o bin/sshlive ./cmd/sshlive`. If you change `internal/web/frontend/src/**`, first run `cd internal/web/frontend && npm install && npm run build` (output goes to `dist/` and is embedded via Go `go:embed`; do not hand-edit dist).
2. **Start**: on Linux/macOS run `./start.sh`, on Windows run `start.bat`; both build if needed, launch the Manager in the background and open the WebUI when a display is present. You can also run `sshlive start -w` directly to start and open the WebUI.
3. **Access**: default `http://127.0.0.1:8534`; the actual port comes from `webui-port` in `~/.sshlive/sshlive.json`. Always stop with `sshlive shutdown`.
4. **Set a password**: the first **remote** access requires setting a password — use `sshlive set-passwd` in the shell, or follow the first-setup page in the WebUI; change it with `sshlive change-passwd`. There is no reset command: run `sshlive shutdown`, delete `~/.sshlive/auth.json` manually, and the next remote access re-enters first-setup.
5. **Common config**: edit `~/.sshlive/sshlive.json`; see `docs/nginx-proxy.md` and `req.md §5` for fields. On invalid input, ordinary fields fall back to defaults while security fields (`trusted_proxies` / `trusted-hosts` / `base_path` / `trusted_proxy_no_token`) reject startup.
6. **Let an agent connect**: copy the entire "sshlive 接入" section from this repository's `AGENTS.md` into the agent's working-directory `AGENTS.md` (append if the file already exists). Content:

#### agent.md (copy into the usage directory)

## sshlive integration

Run `sshlive conduit` with the shell available on the host. The agent only provides the target address, task info and the command; the command runs remotely and the result and exit code are returned verbatim. Channels are managed automatically by sshlive — the agent does not need to worry about ports or channel lifecycle.

- **ZCode / Linux / Git Bash**: use Bash.
- **DeepSeek Harness (Windows default preset)**: use PowerShell; note that `$env:ZCODE_SESSION_ID` / `$env:DSH_SESSION_ID` are read from environment variables — do not hardcode them.

### Request and run a command

```bash
cd /a/sshlive && ./bin/sshlive.exe conduit \
  -host <target IP> -port 22 \
  -agent "<host product name, e.g. ZCode, DeepSeek Harness>" \
  -task "<task name: ASCII phrase>" \
  -session "${ZCODE_SESSION_ID:-$DSH_SESSION_ID}" \
  -- <command> [args...]
```

DSH Windows (PowerShell):

```powershell
$sid = if ($env:ZCODE_SESSION_ID) { $env:ZCODE_SESSION_ID } else { $env:DSH_SESSION_ID }
Set-Location A:\sshlive
.\bin\sshlive.exe conduit -host <target IP> -port 22 -agent "<host product name>" -task "<ASCII phrase>" -session $sid -- <command> [args...]
```

- After `--` is an **argv array**, not passed through a local shell; keep the command and its arguments separate to avoid injection. Multiple arguments are safely quoted before being handed to the remote shell; **for shell scripts, still prefer passing the whole command as a single argument** (e.g. `'echo a; echo b'`).
- `-task`: optional, a pure-ASCII phrase (e.g. `log-analysis`) of 4–12 characters summarizing the current command's purpose; do not use a session title or ID.
- `-session`: in Bash, reference `${ZCODE_SESSION_ID:-$DSH_SESSION_ID}` verbatim; in PowerShell, read it from `$env:ZCODE_SESSION_ID` / `$env:DSH_SESSION_ID` — **do not replace it with a literal value**. When both are unset, the value is an empty string: in that case each call creates a new channel with no buffering, and the channel is released immediately after the command (no session-level reuse).
- **When a parent agent dispatches to a sub-agent, it must not specify a literal `-session`** (e.g. `verify-72931983`) or tell the sub-agent to "make one up" — the sub-agent must be required to read it verbatim from its own environment variables. ZCode / DSH sub-agents each have their own session id (`sess_subagent_agent_*` / sub-Session UUID) and do not inherit the parent's id; hardcoding a placeholder scrambles channel ownership. This is a dispatch-discipline issue; the CLI does not detect placeholders.
- `-agent`: the host product name, not a model name or sub-agent name.
- Exit code: the remote command's exit code is used verbatim as the CLI exit code; an inner ssh connection-layer failure (ssh itself 255) returns 1.

### Probing and startup are built in — agents do not need to probe or start

`sshlive conduit` has built-in probing and on-demand startup; the agent only needs to send the single command above — no need to probe, start or check status itself. If the command fails, just treat it as a "connection/startup failure".

### Channel lifecycle and release

- After a command receives its exit code, a buffering timestamp is stamped (default 30s, configured by `conduit-buffer-seconds`; the agent does not need to care), the return code is streamed to the agent, and then it waits for a reconnect with the same `device_key` + `session_id`;
- During the buffering window, each reconnect **resets the timestamp** (unlimited times) and does not occupy another channel (the pool reuses by `(device_key, session_id)`);
- If no reconnect with the same key arrives when the buffer expires, conduit automatically releases that channel;
- After a Manager restart the channel is lost — the agent just resends the command.

### The role of shutdown (a fallback command, not a routine step)

`sshlive shutdown` is an explicit, idempotent shutdown command — **agents should not call it for routine tasks**. It is only used in these cases:

- the user explicitly asks to shut down sshlive;
- special troubleshooting needs a clean restart (e.g. a config change needs reloading).

It interrupts all connections/channels; under systemd with `Restart=on-failure`, a manual shutdown (exit 0) is not auto-restarted — run `sshlive start` again, or let the user decide.

**Do not** use `POST /api/tunnels/{id}/stop` to close a channel — that is a device-level stop and kills all SSH connections for that host.

### Multi-user server deployment

Prerequisite: **each OS user runs an independent instance with its own `~/.sshlive/`, routed by a different domain**. Different ports on the same host share session cookies (cookies ignore port) and are unsupported; a single domain with different paths can be isolated via `base_path`. There is no in-app multi-tenant account system.

1. For each user, build and start an instance as in "Single-user local deployment" steps 1–2, listening on loopback `127.0.0.1:8534` (ports may differ per user).
2. Edit each user's `~/.sshlive/sshlive.json` with at least the fields below (full details in `docs/nginx-proxy.md`), then restart that user's instance:

```json
{
  "api_token": "<this instance's dedicated static token>",
  "listen": "127.0.0.1:8534",
  "trusted-hosts": ["alice.example.com"],
  "auth_enabled": true,
  "trusted_proxies": ["127.0.0.1"],
  "disable_builtin_login": false
}
```

3. **Let agents connect**: copy the entire "sshlive 接入" section from `AGENTS.md` into the agent's working-directory `AGENTS.md`, same steps and content as step 6 above.
4. Register systemd (so the instance auto-recovers after a crash) and configure the reverse proxy / forward authentication as below.

#### Register systemd

From the repository root run `./reg-systemd.sh`: default `--user` (user-level `~/.config/systemd/user`, no root needed), `--system` requires root. The script generates `sshlive.service` (`WorkingDirectory` = repository root, `Environment=SSHLIVE_SERVE=1`, `ExecStart` pointing at that user's binary, `Restart=on-failure`, `RestartSec=3`), runs `daemon-reload` and `enable`, but does **not** start the service.

Start with `./start.sh` or `sshlive start`; stop with `sshlive shutdown`. Under systemd a manual shutdown (exit 0) is not auto-restarted — run `sshlive start` again.

#### Reverse proxy and forward authentication

Follow `docs/nginx-proxy.md`; templates are `docs/examples/nginx-domain.conf` and `nginx-authelia.conf` (change only the placeholders):

- nginx injects `Authorization: Bearer <this instance's api_token>` server-side; never expose it to the browser. One token per instance, never shared.
- Forward `Host` / `X-Forwarded-Host` / `X-Forwarded-Proto` / `X-Forwarded-For`; the backend adds `Secure` to the session cookie when `X-Forwarded-Proto=https`.
- SSE responses already carry `X-Accel-Buffering: no`, so no extra `proxy_buffering off` is normally needed; set `proxy_read_timeout` to 120s (greater than the 30s heartbeat).
- With Authelia forward auth, set `disable_builtin_login: true` (authentication is delegated to the upstream validator, no built-in login modal) and keep `auth_enabled: true`; lockout/cooldown is handled by Authelia.
- Minimal presets: `reverse_proxy: true` enables proxy compatibility in one switch; `trusted_proxy_no_token: true` skips the token only for trusted-proxy sources (requires `trusted_proxies` or `reverse_proxy`); `base_path: "/alice"` supports single-domain path routing (cookie `Path` follows the prefix).

## Command cheat sheet

```
sshlive
		start [-w [port]]      Start the Manager; with -w also open the WebUI
		shutdown               Shut down the Manager (with completion confirmation)
		conduit []             Run a command remotely via conduit (streams stdout/stderr, exit code = remote code)

		set-passwd             Set the WebUI password for the first time (non-loopback only)
		change-passwd          Change the WebUI password

		-v or --version        Print sshlive version info
		-h or --help           Print help info
		-l or --list-api       Print the HTTP API list (TSV; agent integration entry)
		-b or --browse         Open the running WebUI (errors if backend is not running)

		-s or --status         One-shot status snapshot (does not trigger startup)
		-p or --panel          Live terminal panel (Ctrl+C to exit)

```

## Notes on `conduit`

`conduit` accepts only the complete subcommand name (no abbreviation); all its flags are long-form only: `-host` / `-port` / `-agent` / `-task` / `-session` / `-addr`, with no single-letter aliases (`-addr` is a code-internal override, not listed in help); `-port` defaults to 22.

- After `--` is an argv array, not passed through a local shell; keep command and arguments separate to avoid injection; for shell scripts, still prefer passing the whole command as a single argument (e.g. `'echo a; echo b'`).
- `-session` is read from environment variables (Bash `${ZCODE_SESSION_ID:-$DSH_SESSION_ID}`, PowerShell `$env:`); never hardcode it. When both are unset, each call creates a new channel with no buffering and the channel is released immediately after the command.
- `-task` is optional, an ASCII phrase of 4–12 characters summarizing the command purpose; `-agent` is the host product name, not a model or subagent name.
- The remote exit code is passed through verbatim; an inner ssh connection-layer failure (ssh itself 255) returns 1.
- `sshlive conduit` has built-in probing and on-demand start — agents do not need to probe or start it; `sshlive shutdown` is a fallback command, not a routine one.

<a id="design"></a>

## Design

Why sshlive looks the way it does — a single binary with an embedded WebUI, a CLI/Manager split over loopback HTTP, port-bind single-instance locking, the `conduit` local data plane, OpenSSH transport semantics, and the authentication boundary — is summarized in [design.md](design.md).

Permalink: [https://github.com/NandHyf/SSHLive/blob/master/README.md#design](https://github.com/NandHyf/SSHLive/blob/master/README.md#design).
