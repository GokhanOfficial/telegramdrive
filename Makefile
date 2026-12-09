VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

# Standard portable targets use plain `go` and work on Linux, macOS, Windows,
# and containers. On low-memory Linux hosts (< 4 GB RAM) with systemd, use the
# optional `safe-*` targets (see CONTRIBUTING.md).
.PHONY: build test vet safe-build safe-test safe-vet ci-vet ci-test ci-artifacts

build:
	mkdir -p bin
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/telegramdrive ./cmd/telegramdrive

test:
	go test ./...

vet:
	go vet ./...

safe-build:
	mkdir -p bin
	CGO_ENABLED=0 scripts/safe-go build -ldflags "$(LDFLAGS)" -o bin/telegramdrive ./cmd/telegramdrive

safe-test:
	scripts/safe-go test ./...

safe-vet:
	scripts/safe-go vet ./...

ci-vet:
	go vet ./...

ci-test:
	go test ./...

ci-artifacts:
	mkdir -p dist
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/telegramdrive ./cmd/telegramdrive
	@if [ -d internal/tg/gotd ]; then CGO_ENABLED=0 go test -c -o dist/gotd.test ./internal/tg/gotd; fi
	@if [ -d internal/tg/session ]; then CGO_ENABLED=0 go test -c -o dist/session.test ./internal/tg/session; fi
	@if [ -d cmd/tgspike ]; then CGO_ENABLED=0 go build -o dist/tgspike ./cmd/tgspike; fi
