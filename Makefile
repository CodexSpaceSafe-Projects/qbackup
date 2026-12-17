GO ?= go
VERSION ?= 0.1.1
LDFLAGS = -s -w -X qbackup/internal/cli.Version=$(VERSION)

.PHONY: build test race vet check package print-version

build:
	mkdir -p build
	CGO_ENABLED=0 $(GO) build -trimpath -buildvcs=false -ldflags "$(LDFLAGS)" -o build/qbackup ./cmd/qbackup

test:
	$(GO) test -count=1 ./...

race:
	$(GO) test -race -count=1 ./...

vet:
	$(GO) vet ./...

check: vet test

package: check
	GO="$(GO)" VERSION="$(VERSION)" ./scripts/package.sh

print-version:
	@echo "$(VERSION)"
