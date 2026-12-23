# rules

concise engineering laws. anything a linter, compiler, schema, or test can check belongs in `scripts/check`, not prose.

## [universal]

- **closed axioms:** state the required invariants and explicit non-requirements. minimize state-space dimensionality. for every mutable field, goroutine, channel, wire field or branch, give a concrete counterexample that breaks a named invariant without it. delete the rest.
- **delete before optimizing:** question every requirement; eliminate a failure mode at a higher layer rather than writing a protocol to survive it.
- **highest possible layer:** use vendor structured protocols over screen-scraping, os/network identity over custom auth, and one authoritative store over distributed consensus whenever one authority suffices.
- **normalize at the boundaries:** vendor quirks, dialects, and dirty formats die inside their adapter and never leak into domain, wire, or ui. closed-enum provider ui hints are permitted.
- **cohesive deep modules:** prefer a few deep modules over many shallow wrapper packages; assign complete operations to the owner of their state, lifecycle, or protocol behind narrow explicit contracts and hidden internals.
- **acyclic construction:** dependencies flow strictly one way from edges/adapters through application services to storage/core; capture fixed dependencies at construction, pass execution choices per call, zero mutable package globals.
- **functional core, imperative shell:** keep state transitions, reducers, and projections pure and deterministic; push all i/o to thin edges.
- **use real type & storage enforcement:** encode sum types and constraints in schema/codegen (`oneof`, `enum`) and sql (`STRICT`/`CHECK` with null-safe `CASE`/`IS` logic), never thousands of lines of hand-rolled validator boilerplate.
- **tla+ for irreducible concurrency ONLY:** formally model cross-process or crash-recovery seams; if a local subsystem needs tla+, simplify the design instead of proving the mess.
- **test real collaborators:** exercise owned boundaries together; substitute only external nondeterministic boundaries (such as ai provider wire output) via recorded, sanitized transcripts with explicit provenance. keep pure functional unit tests (zero mocks) for reducers, parsers, and migrations, and deterministic fault-injection, virtual-clock, or tla+ strictly where a healthy stack cannot reproduce the required failure or interleaving.
- **deletion-first adversarial review:** every review first asks what can be deleted so entire bug classes vanish; only then fixes bugs in what survives.
- **doherty <= 400 ms on local ui paint:** measure local interaction separately from cold model boot or network latency; never police keyboard input to fake safety.
- **small prs, docs built to die:** unstructured prose rots fast; schemas, sql, ci checks, and clear code are the durable spec.
- record only irreducible facts; derive everything else — unless a constraint, historical boundary, or latency budget requires materializing it atomically in the same transaction.

## [skid]

- **single static go binary:** `CGO_ENABLED=0` (`darwin/arm64`, `linux/amd64`), zero embedded python/node/c/zig runtimes, zero patched upstream binaries.
- **one boss db:** `dev-server` hub owns `hub.sqlite` (`STRICT`, `WAL`, `foreign_keys(1)` enabled per-connection via DSN, one connection pool with serialized `_txlock=immediate` writers and concurrent file-backed reads).
- **one wire schema:** `proto/skid/v1/skid.proto` (`buf lint` STANDARD + `buf generate`) is the sole rpc contract for go and swift; unary rpcs + server-streaming only; zero bidirectional rpcs, zero hand-rolled wire json structs, zero custom protocol version headers; connect errors carry one typed `RefusalDetail`; unix timestamps are `_unix_ms` and sequence numbers are `int64` everywhere.
- **single-user access:** a local 0600 unix socket or a tailscale whois login on the allowlist admits clients and workers.
- **subscription funding only:** strip inherited session credentials, api keys, and google and claude routing overrides on every launch and probe. verify codex chatgpt accounts, claude first-party subscriptions and settings, and both agy configs with credits disabled before submitting input.
- **one conversation per session**. a `session_id` (uuidv7) survives process exits. only a send or explicit queue drain can wake a dormant conversation. the last durable exit sequence fences the next run, starting at zero. publish a promptless start under the commit lock. only durable native binding activates the matching incarnation. a starting run has no turn, interaction or dispatch. cancel it by observed incarnation.
- **admission and receipts**. start, send and drain return at sqlite commit. the worker owns execution deadlines and durably reports start and input errors and all stop results. binding and consumption events prove success. cancel and answer retain their own waiters. never replay uncertain input.
- **prompt custody**. send every prompt through the same input queue or direct dispatch. retain human text, uploads and overrides through withdrawal, refusal and uncertainty until consumption, explicit dismissal or explicit human descendant clearing. jarvis retains uploads only while queued. mcp never dismisses or clears.
- **mandatory ci gates (`scripts/check`, plus `scripts/check-models` on concurrency changes):** `go test -race ./...`, `golangci-lint`, `buf lint`, acyclic import check, `sqlite3 :memory: < internal/store/schema.sql` (+ negative CHECK tests), and darwin live swift/appkit harness.
