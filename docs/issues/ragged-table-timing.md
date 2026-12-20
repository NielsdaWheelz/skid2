# intermittent ragged table timing failure

on 2026-12-18, `SKID_SWIFT_WIRE=1 ./scripts/check` failed at `CoreModulesTests.swift:99`. folding the 16,384-column ragged table took 408.24 ms against the 400 ms budget. the unchanged test passed on the next live run. the cause is unknown.

reproduce with `SKID_SWIFT_WIRE=1 go test -race -count=1 -v -run TestLiveSwiftE2E ./e2e`. close when the fold reliably stays under 400 ms in the full suite with the same input and assertions.
