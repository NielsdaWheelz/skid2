# intermittent swift wire timeout

`SKID_SWIFT_WIRE=1 go test -race -count=1 -v -run TestLiveSwiftE2E ./e2e` can fail in `swiftWire()` after about 15 seconds. during turn pr c verification, `WireTests.swift:86` received `NSURLErrorDomain -1001` instead of the typed negative-sequence refusal. another run reported the same timeout at the test boundary. unchanged runs also passed. the cause is unknown.

this can fail `scripts/check` even when the appkit and reducer tests pass. close after identifying the stalled request and demonstrating reliable cancellation and typed refusals across repeated live runs.
