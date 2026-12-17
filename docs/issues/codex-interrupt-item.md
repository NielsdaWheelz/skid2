# codex omits the interrupted command completion

codex-cli 0.177.3 emitted `item/started` for `sleep 30`, acknowledged `turn/interrupt` and ended the turn as `interrupted` without a matching `item/completed`. the feed can settle open work at turn end. history has no explicit tool stop.

reproduce with `go run testdata/record.go -scenario turn_events codex`. see `testdata/transcripts/codex/turn_events.jsonl`, lines 114–120. close when a recorded command completion identifies the interruption and replay verifies the stopped call.
