.PHONY: build build-stdio build-linux install install-stdio install-daemon restart-daemon uninstall-daemon run test vet fmt lint clean

BINARY := deepai-gemini-app
STDIO_BINARY := deepai-mcp-stdio
CONFIG ?= config.yaml
DAEMON_LABEL ?= com.millken.deepai-mcp-daemon
DAEMON_SOCK ?= $(HOME)/.local/state/deepai/mcp.sock
DAEMON_CONFIG ?= $(CURDIR)/config.local.yaml
DAEMON_PLIST ?= $(HOME)/Library/LaunchAgents/$(DAEMON_LABEL).plist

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
	@if launchctl print "gui/$$(id -u)/$(DAEMON_LABEL)" >/dev/null 2>&1; then \
		launchctl kickstart -k "gui/$$(id -u)/$(DAEMON_LABEL)"; \
	fi

install-daemon: build-stdio
	mkdir -p ~/.local/bin "$(dir $(DAEMON_PLIST))" "$(dir $(DAEMON_SOCK))"
	install -m 755 ./bin/$(STDIO_BINARY) ~/.local/bin/$(STDIO_BINARY)
	printf '%s\n' \
		'<?xml version="1.0" encoding="UTF-8"?>' \
		'<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">' \
		'<plist version="1.0">' \
		'<dict>' \
		'    <key>Label</key>' \
		'    <string>$(DAEMON_LABEL)</string>' \
		'    <key>ProgramArguments</key>' \
		'    <array>' \
		'        <string>$(HOME)/.local/bin/$(STDIO_BINARY)</string>' \
		'        <string>--listen-unix</string>' \
		'        <string>$(DAEMON_SOCK)</string>' \
		'        <string>--config</string>' \
		'        <string>$(DAEMON_CONFIG)</string>' \
		'    </array>' \
		'    <key>WorkingDirectory</key>' \
		'    <string>$(HOME)</string>' \
		'    <key>EnvironmentVariables</key>' \
		'    <dict>' \
		'        <key>PATH</key>' \
		'        <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>' \
		'    </dict>' \
		'    <key>RunAtLoad</key>' \
		'    <true/>' \
		'    <key>KeepAlive</key>' \
		'    <true/>' \
		'    <key>StandardOutPath</key>' \
		'    <string>$(HOME)/Library/Logs/deepai-mcp-daemon.out.log</string>' \
		'    <key>StandardErrorPath</key>' \
		'    <string>$(HOME)/Library/Logs/deepai-mcp-daemon.err.log</string>' \
		'</dict>' \
		'</plist>' > "$(DAEMON_PLIST)"
	-launchctl bootout "gui/$$(id -u)/$(DAEMON_LABEL)" >/dev/null 2>&1
	launchctl bootstrap "gui/$$(id -u)" "$(DAEMON_PLIST)"

restart-daemon:
	@if launchctl print "gui/$$(id -u)/$(DAEMON_LABEL)" >/dev/null 2>&1; then \
		launchctl kickstart -k "gui/$$(id -u)/$(DAEMON_LABEL)"; \
	elif [ -f "$(DAEMON_PLIST)" ]; then \
		launchctl bootstrap "gui/$$(id -u)" "$(DAEMON_PLIST)"; \
	else \
		echo "LaunchAgent not loaded and plist not found: $(DAEMON_PLIST) (run 'make install-daemon' first)" >&2; \
		exit 1; \
	fi

uninstall-daemon:
	-launchctl bootout "gui/$$(id -u)/$(DAEMON_LABEL)" >/dev/null 2>&1
	rm -f "$(DAEMON_PLIST)"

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
