.PHONY: build build-stdio build-linux install install-stdio run test vet fmt lint clean

BINARY := deepai-gemini-app
STDIO_BINARY := deepai-mcp-stdio
CONFIG ?= config.yaml

build:
	mkdir -p bin
	go build -o ./bin/$(BINARY) ./cmd/$(BINARY)

build-stdio:
	mkdir -p bin
	go build -o ./bin/$(STDIO_BINARY) ./cmd/$(STDIO_BINARY)

build-linux:
	mkdir -p bin
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ./bin/$(BINARY)-linux-amd64 ./cmd/$(BINARY)

# install(1) writes a new file and renames it into place rather than
# overwriting the existing inode, avoiding macOS arm64 ad-hoc code-signature
# vnode cache SIGKILLs.
install: build
	mkdir -p ~/.local/bin
	install -m 755 ./bin/$(BINARY) ~/.local/bin/$(BINARY)

install-stdio: build-stdio
	mkdir -p ~/.local/bin
	install -m 755 ./bin/$(STDIO_BINARY) ~/.local/bin/$(STDIO_BINARY)

run:
	go run ./cmd/$(BINARY) serve --config $(CONFIG)

test:
	go test -race -v ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

lint:
	golangci-lint run ./...

clean:
	rm -rf bin
