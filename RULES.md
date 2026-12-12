# rules

concise engineering laws. anything a linter, compiler, schema, or test can check belongs in `scripts/check`, not prose.

## [universal]

- **delete before optimizing:** question every requirement; eliminate a failure mode at a higher layer rather than writing a protocol to survive it.
- **highest possible layer:** use vendor structured protocols over screen-scraping, os/network identity over custom auth, and one authoritative store over distributed consensus whenever one authority suffices.
- **normalize at the boundaries:** vendor quirks, dialects, and dirty formats die inside their adapter and never leak into domain, wire, or ui.
- **cohesive deep modules:** assign complete operations to the owner of their state, lifecycle, or protocol behind narrow explicit contracts and hidden internals.
- **acyclic construction:** dependencies flow strictly one way from edges/adapters through application services to storage/core; capture fixed dependencies at construction, pass execution choices per call, zero mutable package globals.
- **functional core, imperative shell:** keep state transitions, guards, and projections pure and deterministic; push all i/o to thin edges.
- **use real type & storage enforcement:** encode sum types and constraints in schema/codegen (`oneof`, `enum`) and sql (`STRICT`/`CHECK`), never thousands of lines of hand-rolled validator boilerplate.
- **tla+ for irreducible concurrency ONLY:** formally model cross-process or crash-recovery seams; if a local subsystem needs tla+, simplify the design instead of proving the mess.
- **deletion-first adversarial review:** every review first asks what can be deleted so entire bug classes vanish; only then fixes bugs in what survives.
- **doherty <= 400 ms on local ui paint:** measure local interaction separately from cold model boot or network latency; never police keyboard input to fake safety.
- **small prs, negative loc preferred, docs built to die:** unstructured prose rots fast; schemas, sql, ci checks, and clear code are the durable spec.

## [skid]

- **single static go binary:** `CGO_ENABLED=0` (`darwin/arm64`, `linux/amd64`), zero embedded python/node/c/zig runtimes, zero patched upstream binaries.
- **hard loc cap:** `<= 10,000` nonblank noncomment go prod loc across `cmd/` + `internal/` (excluding `gen/` and `*_test.go`), checked in ci.
- **one boss db:** `dev-server` hub owns `hub.sqlite` (`STRICT`, `WAL`, `foreign_keys(1)` enabled per-connection via DSN, dedicated single-writer pool with `_txlock=immediate` + concurrent read pool).
- **one wire schema:** `proto/skid/v1/skid.proto` (`buf lint` STANDARD + `buf generate`) is the sole wire contract for go and swift; unary rpcs + server-streaming only; zero bidirectional streams, zero hand-rolled wire json structs, zero custom protocol version headers; unix timestamps are `_unix_ms` everywhere.
- **tailscale auth + scoped agent attribution:** tailscale (`tailscale serve` / `LocalClient.WhoIs`) is the sole machine/user auth boundary (mode-0600 unix socket for local cli/mcp). orchestrator agents authenticate their parent session via a scoped `Authorization: Bearer <SKID_SESSION_TOKEN>` mapped to an active `runs` row; hub derives `parent_id` from that token and rejects cross-subtree mutations.
- **zero friction, strict billing guard:** bare-host yolo execution across codex, claude, and agy, with a hard pre-turn refusal in `internal/funding` before any first billed turn if paid api/credit billing could fire.
- **three-lifetime identity:** never conflate `session_id` (durable slot), `run_id` (immutable process incarnation), and `epoch` (monotonic authority generation). all live-run effects bind to `(session_id, run_id, epoch)`.
- **honest crash semantics:** at-most-once dispatch with client `idempotency_key`; write `dispatched` before wire send; lost receipts settle `ambiguous`, never silent replay.
- **mandatory ci gates (`scripts/check`):** `go test -race ./...`, `golangci-lint`, `buf lint`, acyclic import check, `sqlite3 :memory: < internal/store/schema.sql`, loc cap check, and opt-in `codex app-server generate-json-schema` drift test.
