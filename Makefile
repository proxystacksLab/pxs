BINARY := bin/pxs
VERSION ?= $(patsubst v%,%,$(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0-dev))
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
LDFLAGS := -s -w -X github.com/proxystacksLab/pxs/internal/config.Version=$(VERSION) -X github.com/proxystacksLab/pxs/internal/config.Commit=$(COMMIT)

.PHONY: all build test race cover vet lint fmt release-local clean

all: build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/pxs

test:
	CGO_ENABLED=0 go test -count=1 ./...

race:
	CGO_ENABLED=1 go test -race -count=1 ./...

cover:
	CGO_ENABLED=1 go test -race -cover ./...

vet:
	CGO_ENABLED=0 go vet ./...

lint:
	@test -z "$$(gofmt -l cmd internal)" || (echo "Unformatted files:"; gofmt -l cmd internal; exit 1)
	CGO_ENABLED=0 go vet ./...

fmt:
	gofmt -s -w cmd internal

release-local:
	@mkdir -p dist
	@rm -f dist/checksums.txt
	GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/pxs-darwin-arm64 ./cmd/pxs
	GOOS=darwin  GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/pxs-darwin-amd64 ./cmd/pxs
	GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/pxs-linux-amd64 ./cmd/pxs
	GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/pxs-linux-arm64 ./cmd/pxs
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/pxs-windows-amd64.exe ./cmd/pxs
	GOOS=windows GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/pxs-windows-arm64.exe ./cmd/pxs
	cd dist && shasum -a 256 pxs-darwin-arm64 pxs-darwin-amd64 pxs-linux-amd64 pxs-linux-arm64 pxs-windows-amd64.exe pxs-windows-arm64.exe > checksums.txt

clean:
	rm -rf bin/ dist/
