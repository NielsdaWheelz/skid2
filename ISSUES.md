# issues

## agy native search lacks a recording

agy 1.5.31 reported no native `grep_search` and used shell grep. only unit tests cover structured search arguments.

reproduce with `go run testdata/record.go -scenario turn_events agy`. see `testdata/transcripts/agy/turn_events.jsonl`, lines 21–32. close when replay verifies a recorded native search.

## codex omits the interrupted command completion

codex-cli 0.177.3 emitted `item/started` for `sleep 30`, acknowledged `turn/interrupt` and ended the turn as `interrupted` without a matching `item/completed`. the feed can settle open work at turn end. history has no explicit tool stop.

reproduce with `go run testdata/record.go -scenario turn_events codex`. see `testdata/transcripts/codex/turn_events.jsonl`, lines 114–120. close when a recorded command completion identifies the interruption and replay verifies the stopped call.

## bare mcp stdio loses piped replies

i3 requests bare `mcp.StdioTransport`. with go-sdk v1.9.1, the jsonrpc reader cancels active calls on eof and rejects subsequent writes. using the bare transport, piping initialize, initialized and tools/list to `skid mcp` returned zero bytes in five runs. the stdio adapter delays eof until the sdk has written its replies (note: wrapping `mcp.Connection` outside package `mcp` hides the unexported `serverConnection` and `ResponseDropper` hooks).

remove the adapter when `TestUnixDaemonsAndCLI` passes with the bare transport and immediate stdin closure. both the tool list and the hub-backed list_sessions result must arrive before exit.
