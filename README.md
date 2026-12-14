# skid2

single-user, multi-machine control plane for `codex`, `claude`, and `agy` coding agents.

one static `CGO_ENABLED=0` go binary (`skid`), one always-on hub (`dev-server`), thin host workers (`macbook`, `dev-server`, `desktop`, `huawei`), one `.proto` wire schema generating zero-drift go and swift clients, built-in mcp server + cli for agent-to-agent and `jarvis`/`nexus` coordination, and native swift apps (macos first, then ios from the same codebase).

## conversations

`skid start` creates a conversation. `skid close <id>` stops its process and keeps the transcript. `skid ls --all` includes up to 200 of the most recently updated ended or failed sessions. if the provider assigned a native id, `skid send <id> "continue"` wakes that conversation on its original host and profile, in its existing worktree or working directory. the session id, sidebar row and transcript stay the same. the macos composer and mcp `send_message` use the same operation.

## topology

```text
clients: skid cli · jarvis/nexus & agent mcp · swift (macos / ios)
                           │
                           │ ConnectRPC (unary + SubscribeEvents)
                           │ auth: Tailscale Serve / LocalClient.WhoIs
                           ▼
               skid hub (dev-server)
       1 SQLite WAL DB (4 tables) · event log · mcp · quota
                           │
                           │ 1 outbound command stream + unary reports per host
         ┌─────────────────┼─────────────────┐
         ▼                 ▼                 ▼
  worker (macbook)  worker (dev-server)  worker (desktop)
  3 native go drivers · attachments · worktree/diff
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
- no android client unless explicitly added after swift macos + ios ship

## hard size budget

- entire go repo (`cmd/` + `internal/`, nonblank noncomment prod loc, excluding generated `gen/` and `*_test.go`): **<= 3,800 loc**, enforced by `scripts/check`.
- if a feature breaks the budget, delete something before merging.

## living files

- [RULES.md](RULES.md): engineering rules split into `[universal]` and `[skid]`.
- [SPEC.md](SPEC.md): single unified master spec (built to shrink/die as code ships).
- [buf.yaml](buf.yaml) & [proto/skid/v1/skid.proto](proto/skid/v1/skid.proto): authoritative wire contract.
- [internal/store/schema.sql](internal/store/schema.sql): authoritative hub sqlite schema.
