GO ?= $(shell command -v go 2>/dev/null || echo /usr/local/go/bin/go)
BINARY := bin/udp-airband-server

.PHONY: build test verify run

build:
	$(GO) build -buildvcs=false -trimpath -o $(BINARY) .

run: build
	./$(BINARY) $(ARGS)

test:
	$(GO) vet -buildvcs=false ./...
	$(GO) test -buildvcs=false -race ./...

# Optional comparison with the original implementation. Run npm ci first.
verify: build test
	$(GO) test -buildvcs=false -tags=nodeparity -run TestNodeParity -v ./internal/audio
	AIRBAND_BINARY="$(CURDIR)/$(BINARY)" npm test
