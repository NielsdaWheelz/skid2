# agy native search lacks a recording

agy 1.5.31 reported no native `grep_search` and used shell grep. only unit tests cover structured search arguments.

reproduce with `go run testdata/record.go -scenario turn_events agy`. see `testdata/transcripts/agy/turn_events.jsonl`, lines 21–32. close when replay verifies a recorded native search.
