.PHONY: build build-stdio build-linux build-stdio-linux install install-stdio install-daemon restart-daemon uninstall-daemon tasks run test vet fmt lint clean

HOST_OS := $(shell go env GOOS)
HOST_ARCH := $(shell go env GOARCH)
GOOS ?= $(HOST_OS)
GOARCH ?= $(HOST_ARCH)
CGO_ENABLED ?= 0
BINARY := deepai-gemini-app
STDIO_BINARY := deepai-mcp-stdio
LINUX_ARCH ?= amd64
CONFIG ?= config.yaml
DAEMON_LABEL ?= com.millken.deepai-mcp-daemon
DAEMON_SOCK ?= $(HOME)/.local/state/deepai/mcp.sock
DAEMON_CONFIG ?= $(CURDIR)/config.local.yaml
DAEMON_PLIST ?= $(HOME)/Library/LaunchAgents/$(DAEMON_LABEL).plist
SYSTEMD_UNIT ?= deepai-mcp-daemon.service
SYSTEMD_UNIT_PATH ?= $(HOME)/.config/systemd/user/$(SYSTEMD_UNIT)

build:
	mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o ./bin/$(BINARY) ./cmd/$(BINARY)

build-stdio:
	mkdir -p bin
	CGO_ENABLED=$(CGO_ENABLED) GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o ./bin/$(STDIO_BINARY) ./cmd/$(STDIO_BINARY)

build-linux:
	mkdir -p bin
	CGO_ENABLED=0 GOOS=linux GOARCH=$(LINUX_ARCH) go build -o ./bin/$(BINARY)-linux-$(LINUX_ARCH) ./cmd/$(BINARY)

build-stdio-linux:
	mkdir -p bin
	CGO_ENABLED=0 GOOS=linux GOARCH=$(LINUX_ARCH) go build -o ./bin/$(STDIO_BINARY)-linux-$(LINUX_ARCH) ./cmd/$(STDIO_BINARY)

# install(1) writes a new file and renames it into place rather than
# overwriting the existing inode, avoiding macOS arm64 ad-hoc code-signature
# vnode cache SIGKILLs and Linux ETXTBSY on running binaries.
install: build
	mkdir -p ~/.local/bin
	install -m 755 ./bin/$(BINARY) ~/.local/bin/$(BINARY)

ifeq ($(HOST_OS),darwin)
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
else ifeq ($(HOST_OS),linux)
install-stdio: build-stdio
	mkdir -p ~/.local/bin
	install -m 755 ./bin/$(STDIO_BINARY) ~/.local/bin/$(STDIO_BINARY)
	@if command -v systemctl >/dev/null 2>&1 && systemctl --user is-active --quiet "$(SYSTEMD_UNIT)" 2>/dev/null; then \
		systemctl --user restart "$(SYSTEMD_UNIT)"; \
	fi

install-daemon: build-stdio
	mkdir -p ~/.local/bin "$(dir $(SYSTEMD_UNIT_PATH))" "$(dir $(DAEMON_SOCK))"
	install -m 755 ./bin/$(STDIO_BINARY) ~/.local/bin/$(STDIO_BINARY)
	printf '%s\n' \
		'[Unit]' \
		'Description=DeepAI Local MCP Unix Socket Daemon' \
		'After=default.target' \
		'' \
		'[Service]' \
		'Type=simple' \
		'WorkingDirectory=$(HOME)' \
		'ExecStart=$(HOME)/.local/bin/$(STDIO_BINARY) --listen-unix $(DAEMON_SOCK) --config $(DAEMON_CONFIG)' \
		'Environment="PATH=$(HOME)/.local/bin:/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin"' \
		'Restart=always' \
		'RestartSec=2' \
		'' \
		'[Install]' \
		'WantedBy=default.target' > "$(SYSTEMD_UNIT_PATH)"
	systemctl --user daemon-reload
	systemctl --user enable "$(SYSTEMD_UNIT)"
	systemctl --user restart "$(SYSTEMD_UNIT)"

restart-daemon:
	@if [ -f "$(SYSTEMD_UNIT_PATH)" ]; then \
		systemctl --user daemon-reload; \
		systemctl --user restart "$(SYSTEMD_UNIT)"; \
	else \
		echo "systemd user unit not found: $(SYSTEMD_UNIT_PATH) (run 'make install-daemon' first)" >&2; \
		exit 1; \
	fi

uninstall-daemon:
	-systemctl --user disable --now "$(SYSTEMD_UNIT)" >/dev/null 2>&1
	rm -f "$(SYSTEMD_UNIT_PATH)"
	-systemctl --user daemon-reload >/dev/null 2>&1
else
install-stdio: build-stdio
	mkdir -p ~/.local/bin
	install -m 755 ./bin/$(STDIO_BINARY) ~/.local/bin/$(STDIO_BINARY)

install-daemon restart-daemon uninstall-daemon:
	@echo "Daemon targets are only supported on macOS (launchd) and Linux (systemd --user); got $(HOST_OS)" >&2
	@exit 1
endif

tasks:
	@$(HOME)/.local/bin/$(STDIO_BINARY) --connect "$(DAEMON_SOCK)" --tasks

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
