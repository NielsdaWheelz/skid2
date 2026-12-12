# skid2

single-user, multi-machine control plane for `codex`, `claude`, and `agy` coding agents.

one static `CGO_ENABLED=0` go binary (`skid`), one always-on hub (`dev-server`), thin host workers (`macbook`, `dev-server`, `desktop`, `huawei`), one `.proto` wire schema generating zero-drift go and swift clients, built-in mcp server + cli for agent-to-agent and `jarvis`/`nexus` coordination, and native swift apps (macos first, then ios from the same codebase).

## topology

```text
clients: skid cli · jarvis/nexus & orchestrator mcp · swift (macos / ios)
                           │
                           │ ConnectRPC (Protobuf + JSON, unary + SubscribeEvents)
                           │ auth: Tailscale Serve / LocalClient.WhoIs
                           ▼
               skid hub (dev-server)
       1 SQLite WAL DB (7 tables) · event log · mcp
                           │
                           │ 1 outbound command stream + unary reports per host
         ┌─────────────────┼─────────────────┐
         ▼                 ▼                 ▼
  worker (macbook)  worker (dev-server)  worker (desktop)
  billing guard · 3 native go drivers · worktree/diff · quota reader
```

## hard non-goals (ban list)

do not add any of these to `skid2`. if a requirement seems to demand one, delete the requirement or move it to an external tool.

- no `tmux`, no patched vendor binaries, no patched upstream libraries
- no embedded terminal emulator, no pty relay, no tui (`bubbletea`, `libghostty-vt`, `xterm.js`)
- no embedded python, node, esbuild, or headless chrome runtimes
- no multi-boss peer mesh, no crdt quota gossip, no distributed 2pc close or reparenting
- no custom machine/user auth, qr pairing, or replicated bearer files (tailscale is the auth boundary)
- no permission ladders, os sandboxes, workspace-trust modals, or skid-owned plan mode (billing guard ONLY)
- no vendor-specific promo billing flows in core (e.g. codex credit redemption — use `manage_url`)
- no document/ooxml/html/mermaid previews, file explorer, or git-write/pr creation ui (read-only diff + isolated session worktree ONLY)
- no external unowned chat crawler/preview pool (only skid-owned sessions + explicit `resume_native_id`)
- no android client unless explicitly added after swift macos + ios ship

## hard size budget

- entire go repo (`cmd/` + `internal/`, nonblank noncomment prod loc, excluding generated `gen/` and `*_test.go`): **<= 10,000 loc**, enforced by `scripts/check`.
- if a feature breaks the budget, delete something before merging.

## living files

- [RULES.md](RULES.md): engineering rules split into `[universal]` and `[skid]`.
- [SPEC.md](SPEC.md): single unified master spec (built to shrink/die as code ships).
- [proto/skid/v1/skid.proto](proto/skid/v1/skid.proto): authoritative wire contract.
- [internal/store/schema.sql](internal/store/schema.sql): authoritative hub sqlite schema.
