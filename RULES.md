# rules

concise engineering laws. anything a linter, compiler, schema, or test can check belongs in `scripts/check`, not prose.

## [universal]

- **delete before optimizing:** question every requirement; eliminate a failure mode at a higher layer rather than writing a protocol to survive it.
- **highest possible layer:** use vendor structured protocols over screen-scraping, os/network identity over custom auth, and one authoritative store over distributed consensus whenever one authority suffices.
- **normalize at the boundaries:** vendor quirks, dialects, and dirty formats die inside their adapter and never leak into domain, wire, or ui.
- **cohesive deep modules:** prefer a few deep modules over many shallow wrapper packages; assign complete operations to the owner of their state, lifecycle, or protocol behind narrow explicit contracts and hidden internals.
- **acyclic construction:** dependencies flow strictly one way from edges/adapters through application services to storage/core; capture fixed dependencies at construction, pass execution choices per call, zero mutable package globals.
- **functional core, imperative shell:** keep state transitions, reducers, and projections pure and deterministic; push all i/o to thin edges.
- **use real type & storage enforcement:** encode sum types and constraints in schema/codegen (`oneof`, `enum`) and sql (`STRICT`/`CHECK` with null-safe `CASE`/`IS` logic), never thousands of lines of hand-rolled validator boilerplate.
- **tla+ for irreducible concurrency ONLY:** formally model cross-process or crash-recovery seams; if a local subsystem needs tla+, simplify the design instead of proving the mess.
- **deletion-first adversarial review:** every review first asks what can be deleted so entire bug classes vanish; only then fixes bugs in what survives.
- **doherty <= 400 ms on local ui paint:** measure local interaction separately from cold model boot or network latency; never police keyboard input to fake safety.
- **small prs, negative loc preferred, docs built to die:** unstructured prose rots fast; schemas, sql, ci checks, and clear code are the durable spec.
- record only irreducible facts; derive everything else — unless a constraint, historical boundary, or latency budget requires materializing it atomically in the same transaction.

## [skid]

- **single static go binary:** `CGO_ENABLED=0` (`darwin/arm64`, `linux/amd64`), zero embedded python/node/c/zig runtimes, zero patched upstream binaries.
- **hard loc cap:** `<= 5,000` nonblank noncomment go prod loc across `cmd/` + `internal/` (excluding `gen/` and `*_test.go`), checked in ci.
- **one boss db:** `dev-server` hub owns `hub.sqlite` (`STRICT`, `WAL`, `foreign_keys(1)` enabled per-connection via DSN, dedicated single-writer pool with `_txlock=immediate` + concurrent read pool).
- **one wire schema:** `proto/skid/v1/skid.proto` (`buf lint` STANDARD + `buf generate`) is the sole rpc contract for go and swift; unary rpcs + server-streaming only (plus `/v1/shells/{id}/ws` raw byte relay for plain shells); zero bidirectional rpcs, zero hand-rolled wire json structs, zero custom protocol version headers; connect errors carry one typed `RefusalDetail`; unix timestamps are `_unix_ms` and sequence numbers are `int64` everywhere.
- **tailscale node auth + cooperative session attribution:** tailscale `LocalClient.WhoIs` binds workers to their registered tailscale node (not just user login) and authenticates remote human/jarvis clients (mode-0600 unix socket locally). every session gets a scoped `SKID_SESSION_TOKEN` for cooperative blast-radius containment and provenance (not an os sandbox); reject non-empty `Origin` headers on all websocket endpoints.
- **zero friction, zero nanny guards:** bare-host yolo execution across codex, claude, and agy; strip ONLY the 7 provider api-key vars (`OPENAI_API_KEY`, `CODEX_API_KEY`, `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_FOUNDRY_API_KEY`, `GEMINI_API_KEY`, `GOOGLE_API_KEY`) on child spawn.
- **one-run-per-session identity:** `session_id` (uuidv7) IS the immutable process incarnation; resuming a past conversation spawns a fresh `session_id` with `resume_native_id`. terminal phases (`ended`, `failed`) are strictly monotonic.
- **honest crash semantics:** at-most-once dispatch with client `idempotency_key`; write `dispatched` before wire send; lost receipts settle `ambiguous`, never silent replay.
- **mandatory ci gates (`scripts/check`):** `go test -race ./...`, `golangci-lint`, `buf lint`, acyclic import check, `sqlite3 :memory: < internal/store/schema.sql` (+ negative CHECK tests), `<= 5,000` loc cap check, and opt-in `codex app-server generate-json-schema --experimental` drift test.
