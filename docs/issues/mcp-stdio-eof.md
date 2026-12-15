# bare mcp stdio loses piped replies

i3 requests bare `mcp.StdioTransport`. with go-sdk v1.9.1, the jsonrpc reader cancels active calls on eof and rejects subsequent writes. using the bare transport, piping initialize, initialized and tools/list to `skid mcp` returned zero bytes in five runs. the stdio adapter delays eof until the sdk has written its replies (note: wrapping `mcp.Connection` outside package `mcp` hides the unexported `serverConnection` and `ResponseDropper` hooks).

remove the adapter when `TestUnixDaemonsAndCLI` passes with the bare transport and immediate stdin closure. both the tool list and the hub-backed list_sessions result must arrive before exit.
