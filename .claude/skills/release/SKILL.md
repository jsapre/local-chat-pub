---
name: release
description: Build release binaries of tnchi-chat for all target OS/architectures and verify them.
disable-model-invocation: true
---

# Release build

1. Run `make gen` and confirm `git status` shows no diff in `gen/` or `web/src/gen/`. If it does, stop and report: the generated code is stale.
2. Run `make test`. Stop if it fails.
3. Run `make web`, then confirm that `web/dist/index.html` exists.
4. Run `make release VERSION=<version>`. Each target is built with `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=<version>"`.
5. Verify the output:
   - `ls -lh dist/` should list one binary per target: darwin/amd64, darwin/arm64, linux/amd64, linux/arm64, linux/arm (v7) and windows/amd64 (`.exe`).
   - `file dist/*` should show the expected format and architecture for each.
   - Run the host binary with `-version` to check it prints the version.
   - Run the host binary with `-data-dir "$(mktemp -d)" -addr 127.0.0.1:18443`. Then `curl -sk https://127.0.0.1:18443/` should return the SPA HTML, and `curl -sk https://127.0.0.1:18443/ca.crt` should return a PEM cert. Stop the process afterwards.
6. Report the binary sizes and the results of the checks.
