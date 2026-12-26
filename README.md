# skid2

single-user, multi-machine control plane for `codex`, `claude`, and `agy` coding agents.

one static `CGO_ENABLED=0` go binary (`skid`), one always-on hub (`dev-server`), thin host workers (`macbook`, `dev-server`, `desktop`, `huawei`), one `.proto` wire schema generating zero-drift go and typescript clients, built-in mcp server + cli for agent-to-agent and `jarvis`/`nexus` coordination, and an embedded web app for linux, macos, android and iphone.

## conversations

`skid start` creates a conversation. `skid close <id>` stops its process and keeps the transcript. `skid ls --all` includes up to 200 of the most recently updated ended or failed sessions. if the provider assigned a native id, `skid send <id> "continue"` wakes that conversation on its original host and profile, in its existing worktree or working directory. the session id, sidebar row and transcript stay the same. the web composer and mcp `send_message` use the same operation.

## web client

open the hub’s https address in a browser. drafts are per tab. attach files again if a tab is discarded before send. submitted prompts stay in the shared outbox until taken, restored or dismissed. use ctrl or command with enter to send, period to stop, shift and period to confirm close, or k to find a session.

run `scripts/gen-proto` after schema or client changes. `scripts/check` needs bun 1.3.14, firefox 161 and certutil in addition to the go, buf, lint and sqlite tools.

## topology

```text
clients: skid cli · jarvis/nexus & agent mcp · web (desktop / mobile)
                           │
                           │ ConnectRPC (unary + Watch)
                           │ auth: Tailscale Serve / LocalClient.WhoIs
                           ▼
               skid hub (dev-server)
       1 SQLite WAL DB · event log · optional memory export · mcp · quota scheduling
                           │
                           │ 1 outbound command stream + unary reports per host
         ┌─────────────────┼─────────────────┐
         ▼                 ▼                 ▼
  worker (macbook)  worker (dev-server)  worker (desktop)
  3 native go drivers · quota probes · attachments · worktree/diff
```

## hard non-goals (ban list)

do not add any of these to `skid2`. if a requirement seems to demand one, delete the requirement or move it to an external tool.

- no `tmux`, no patched vendor binaries, no patched upstream libraries
- no server-side terminal emulator, no screen-scraping, no agents inside ptys, no tui (`bubbletea`, `libghostty-vt`, `xterm.js`)
- no embedded python, node, esbuild, or headless chrome runtimes
- no multi-boss peer mesh, no crdt quota gossip, no distributed 2pc close or reparenting
- no custom machine/user auth, qr pairing, or replicated bearer files (tailscale is the auth boundary)
- no permission ladders, os sandboxes, workspace-trust modals, paternalistic billing-policy crawlers, or skid-owned plan mode (strip provider api-key vars on child spawn)
- no vendor-specific promo billing flows in core (e.g. codex credit redemption — use `manage_url`)
- no active llm title-sampling calls or `.jsonl` file tailers (use pushed native titles, else first prompt / cwd, plus manual rename)
- no document/ooxml/html/mermaid previews, file explorer, image decoders/resizers, or git-write/pr creation ui (read-only diff + isolated session worktree ONLY)
- no external chat discovery or import by native id. only skid-owned conversations can wake


## living files

- [RULES.md](RULES.md): engineering rules split into `[universal]` and `[skid]`.
- [SPEC.md](SPEC.md): single unified master spec (built to shrink/die as code ships).
- [buf.yaml](buf.yaml) & [proto/skid/v1/skid.proto](proto/skid/v1/skid.proto): authoritative wire contract.
- [internal/store/schema.sql](internal/store/schema.sql): authoritative hub sqlite schema.
