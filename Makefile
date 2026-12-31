GO ?= $(shell command -v go 2>/dev/null || echo /usr/local/go/bin/go)
BINARY := bin/udp-airband-server
BUILD_FLAGS := -buildvcs=false -trimpath -ldflags="-s -w"

.PHONY: build run test verify release

build:
	CGO_ENABLED=1 $(GO) build $(BUILD_FLAGS) -o $(BINARY) .

run: build
	./$(BINARY) $(ARGS)

test:
	$(GO) vet -buildvcs=false ./...
	$(GO) test -buildvcs=false ./...

# Node is only a test runner for browser JavaScript and HTTP integration.
verify: build test
	$(GO) test -buildvcs=false -race ./...
	@set -e; for f in admin/*.js assets/*.js assets/*.mjs; do node --check "$$f"; done
	@set -e; for f in test/*.js; do node "$$f"; done

release:
	GO="$(GO)" sh tools/release.sh
