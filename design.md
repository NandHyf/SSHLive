# sshlive — Design Notes

Notes on the decisions that shape sshlive. Implementation details live in the code; deployment-specific history is intentionally omitted. All addresses and hostnames shown here are examples (`127.0.0.1`, `example.com`).

中文版本：[design-zh.md](design-zh.md).

## 1. One binary, WebUI embedded

**Context.** sshlive is a personal, single-user daemon. Shipping a separate web server alongside the Go process would add an install step and a second thing to keep alive.

**Decision.** The built frontend is embedded into the Go binary with `go:embed`, and the Manager serves it from its own HTTP server.

**Consequence.** Runtime needs only one executable and no static files. Rebuilding the frontend therefore requires rebuilding the binary.

## 2. CLI is a short-lived client over loopback HTTP

**Context.** Command-line invocations come and go; connections and channel state must outlive them.

**Decision.** The CLI does not manage SSH connections itself. It calls the long-running Manager over loopback HTTP (`127.0.0.1`) through a small `ipc` transport abstraction. The Manager owns all state.

**Consequence.** CLI commands are cheap and stateless, and there is exactly one place where state changes happen.

## 3. Single instance via port bind

**Context.** Multiple CLI calls must find the same Manager, without lock files that can go stale.

**Decision.** Binding the configured listen address *is* the single-instance lock. A second process that fails to bind is treated as "already running" and switches to the health-check path.

**Consequence.** No lock file, no stale-lock recovery, no extra dependency.

## 4. `conduit`: local endpoint, no local token

**Context.** Coding agents need to run commands on a remote host through an existing SSH tunnel. Handing them a local API token would create a second credential to distribute and rotate.

**Decision.** The Manager exposes a local data-plane endpoint — a Windows named pipe (`go-winio`) or a Unix domain socket — discovered via `/api/meta`. OS-level permissions provide isolation; no token is required for this local endpoint. The inner SSH command's exit code is streamed back verbatim and drives channel release.

**Consequence.** Agents need no local secret. A command's lifetime is tied to the channel's lifetime, so cancelled or finished commands do not leak connections.

## 5. Keep OpenSSH transport semantics

**Context.** Replacing `ssh` with an in-process SSH stack would mean tracking algorithm changes and host-key behaviour ourselves.

**Decision.** Reuse the system `ssh` client with `-N` forwarding and strict host-key checking against the real `host:port`. The project reads and displays `known_hosts` entries but never writes them.

**Consequence.** Host-key verification behaves exactly as OpenSSH users expect, at the cost of depending on an installed `ssh` client.

## 6. Authentication boundary

**Context.** A loopback-only tool should be zero-interaction, while the same UI exposed on a network must not be anonymous.

**Decision.** Loopback listeners use `Host` / `Origin` / `Sec-Fetch-Site` checks and require no token by default. Non-loopback listeners require an explicitly configured static Bearer token plus a password state machine. Session cookies are in-memory only and die with the browser session; `GET /api/health` remains unauthenticated for probing.

**Consequence.** Local use needs no setup; remote exposure is opt-in and cannot be enabled with an empty token.

## 7. Proxy support is opt-in

**Context.** Reverse-proxy deployments need to relax same-origin rules, but those relaxations must never happen implicitly.

**Decision.** `reverse_proxy` groups the proxy-compatible switches. `trusted_proxies` limits which sources may supply `X-Forwarded-*` headers; `trusted-hosts` extends the `Host` / `Origin` allowlist for direct non-loopback access; `base_path` supports single-domain path routing. Static web assets are exempt from the token requirement so the browser can load the login page first.

**Consequence.** Default direct mode keeps strict same-origin semantics. Relaxations are explicit, narrow, and visible in configuration.

## 8. One source of truth for colors and tones

**Context.** Semantic colors (device state, log level, toast level, theme compatibility) tend to drift when each page picks its own values.

**Decision.** All UI colors come from a single canonical palette file. Semantic meanings are mapped to canonical tones in one module and rendered through shared CSS tokens. Components neither define inline colors nor remap a semantic level to a different value.

**Consequence.** A semantic color change has exactly one place to edit, and every consumer stays in sync.
