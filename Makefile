BIN       := tnchi-chat
PKG       := ./cmd/tnchi-chat
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS   := -s -w -X main.version=$(VERSION)
GOBUILD   := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"
BUF       := web/node_modules/.bin/buf
PLATFORMS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 linux/arm windows/amd64

.PHONY: all gen web build release dev test lint clean

all: build

# npm ci only when the lockfile changed.
web/node_modules/.installed: web/package.json web/package-lock.json
	cd web && npm ci
	@touch $@

## gen: regenerate Go + TS code from proto/ (commit the result)
gen: web/node_modules/.installed
	$(BUF) lint
	$(BUF) generate

## web: build the React UI into web/dist (embedded by web/embed.go)
web: web/node_modules/.installed
	cd web && npm run build

## build: UI + host binary at bin/tnchi-chat
build: web
	$(GOBUILD) -o bin/$(BIN) $(PKG)

## release: UI + binaries for every platform in dist/
release: web
	@rm -rf dist && mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; \
		[ "$$os" = windows ] && ext=.exe; \
		out=dist/$(BIN)-$$os-$$arch$$ext; \
		echo "building $$out"; \
		GOOS=$$os GOARCH=$$arch GOARM=7 $(GOBUILD) -o $$out $(PKG) || exit 1; \
	done

## dev: Go server on :8443 (PIN 0000-0000-0000, admin PIN 9999-9999-9999) + Vite dev server (proxying API calls to Go)
dev: web/node_modules/.installed
	@trap 'kill 0' INT TERM EXIT; \
	go run $(PKG) -data-dir ./tnchi-data -pin 0000-0000-0000 -admin-pin 9999-9999-9999 -v & \
	(cd web && npm run dev) & \
	wait

## test: go vet, race-enabled Go tests, TS typecheck
test: web/node_modules/.installed
	go vet ./...
	go test -race ./...
	cd web && npm run typecheck

## lint: gofmt check, go vet, eslint
lint: web/node_modules/.installed
	@out=$$(gofmt -l cmd internal web/*.go); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet ./...
	cd web && npm run lint

clean:
	rm -rf bin dist web/dist/assets web/dist/index.html web/dist/favicon.svg
