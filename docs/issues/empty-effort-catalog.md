# last effort removed from a model

start a codex session with effort `high`. keep its model id in the catalog, remove all its effort choices, then send while idle.

`preferredEffort` returns an empty string. for an unchanged model, `codexSend`, `startRun` and `UpdateModelEffort` all interpret that as inheritance. the retired effort can survive both the turn and the next wake. if any choice remains, the composer sends a concrete replacement.

resolved when the turn and next wake both omit the retired effort, while an ordinary send with omitted settings still inherits a valid effort.
