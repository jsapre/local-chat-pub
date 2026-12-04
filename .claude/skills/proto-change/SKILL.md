---
name: proto-change
description: Add or change an RPC, message or field in the chat API (proto/tnchi/chat/v1). Use whenever the browser↔server contract changes.
---

# Changing the API contract

1. Edit the `.proto` under `proto/tnchi/chat/v1/`.
   - Never reuse or renumber field numbers. Mark removed fields as `reserved`.
   - Name requests and responses `<Rpc>Request` / `<Rpc>Response`, even when they are empty.
   - Live updates belong on the `ChatService.Subscribe` server stream as a new `oneof` case. Do not add a new stream.
2. Run `make gen`. This regenerates `gen/` (Go) and `web/src/gen/` (TS). Never hand-edit generated files.
3. Run `go build ./...`. The compiler will list the handler methods in `internal/rpc` that are now unimplemented.
4. Implement the handler in `internal/rpc`.
   - Validate input there.
   - Call `internal/store` and `internal/chat`.
   - Map errors to `connect.NewError(connect.CodeX, err)`. Use `InvalidArgument` for bad input, `NotFound`, `PermissionDenied`, and `Unauthenticated` for a missing session.
5. If the RPC needs auth, make sure it goes through the auth interceptor. `AuthService.Join` is the only unauthenticated RPC.
6. Update the client code in `web/src/` that calls the RPC. Types come from `web/src/gen/`.
7. Add or adjust tests: a handler test using `httptest` with the generated Connect client, and store tests if queries changed.
8. Run `make test`.
