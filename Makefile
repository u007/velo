# veto build targets: build | install | build-all | test | vet | clean
BINARY  := veto
VERSION ?= dev
PREFIX  ?= $(HOME)/.local
LDFLAGS := -s -w -X main.version=$(VERSION)
GOOS_GOARCH := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

.PHONY: build install build-all test vet clean all

all: build test

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/veto

install:
	mkdir -p $(PREFIX)/bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(PREFIX)/bin/$(BINARY) ./cmd/veto

build-all:
	mkdir -p dist
	@for target in $(GOOS_GOARCH); do \
		os=$${target%/*}; arch=$${target#*/}; \
		ext=""; [ "$$os" = "windows" ] && ext=".exe"; \
		echo "building $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-$$os-$$arch$$ext ./cmd/veto || exit 1; \
	done

test:
	go test ./...

vet:
	go vet ./...

clean:
	rm -rf dist $(BINARY) $(BINARY).exe
