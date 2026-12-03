# Changelog

## v0.1.1

- Relay `draw_stream` point batches and cancellation messages from the active drawer to other players as they arrive.
- Advertise `draw_stream` support in room state so newer clients can fall back to completed strokes on older servers.
- Preserve the existing `draw`, undo, and clear protocol for older Android clients.
- Test that multiple point batches arrive over real WebSockets before a completed stroke is sent, and that only the active drawer can relay them.

## v0.1.0

- Make room admission atomic, enforce capacity, and prevent room ID collisions from overwriting active rooms.
- Close connections and cancel game loops when rooms stop; expire abandoned lobbies and clean up slow clients.
- Preserve scores and restore the current turn on reconnect; ignore events and disconnects from replaced connections.
- Transfer the host on disconnect and require the connected host and at least two players to start.
- Restrict drawing, undo, and clear events to the current drawer; reject client-supplied server events.
- Accept guesses immediately after turn start, reject stale or duplicate guesses, and end turns when the drawer or remaining guessers leave.
- Track three rounds correctly, synchronize player scores, and emit game-over results.
- Validate HTTP and WebSocket requests, limit body/message sizes, check WebSocket write errors, and set write deadlines.
- Pin the Gorilla WebSocket fix for GO-2026-6278 and update its network dependency.
- Add regression tests, real WebSocket integration tests, and CI checks.

Validation: `go test -race -timeout 60s ./...`, `go vet ./...`, and `go build ./cmd/server`.
