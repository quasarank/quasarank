SHELL := /usr/bin/env bash

ifeq ($(strip $(PREFIX)),)
override PREFIX := $(HOME)/.local
endif
ifeq ($(strip $(BINDIR)),)
override BINDIR := $(PREFIX)/bin
endif
ifeq ($(strip $(XDG_CONFIG_HOME)),)
override XDG_CONFIG_HOME := $(HOME)/.config
endif
ifeq ($(strip $(XDG_DATA_HOME)),)
override XDG_DATA_HOME := $(HOME)/.local/share
endif
ifeq ($(strip $(XDG_CACHE_HOME)),)
override XDG_CACHE_HOME := $(HOME)/.cache
endif

VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)

.PHONY: db-init lint test web-build build install uninstall purge dev clean-room-check restore-ui-placeholders license-check

db-init:
	./scripts/db-init.sh

lint:
	python3 ./scripts/env-align-check.py
	@bad="$$(gofmt -l .)"; if [ -n "$$bad" ]; then printf 'gofmt drift:\n%s\n' "$$bad" >&2; exit 1; fi
	go vet ./...
	npm --prefix ./web run lint
	npm --prefix ./web run typecheck

test:
	@set -euo pipefail; \
	go test -p 6 -parallel 6 -race ./...; \
	python3 -m unittest discover -s ./scripts/tests; \
	npm --prefix ./web run test

# go mod download fetches every module in go.mod (including platform-only ones that
# go vet/go test never unpack), so the offline license scan sees a complete module cache.
license-check:
	go mod download
	python3 ./scripts/license-check.py

# The post-build audit fails the build if the single-file widget bundle loads
# anything from another origin (spec 5.1 and 8.2). It also passes on the
# committed placeholder.
web-build:
	npm --prefix ./web run build && python3 ./scripts/widget-bundle-audit.py ./internal/ui/widget/index.html

build: web-build
	mkdir -p ./bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o ./bin/quasarank ./cmd/quasarank

install: build
	@set -euo pipefail; \
	install -d -m 0755 "$(BINDIR)"; \
	install -m 0755 ./bin/quasarank "$(BINDIR)/quasarank"; \
	install -d -m 0700 "$(XDG_CONFIG_HOME)/quasarank" "$(XDG_DATA_HOME)/quasarank" "$(XDG_CACHE_HOME)/quasarank"; \
	if [ ! -e "$(XDG_CONFIG_HOME)/quasarank/.env" ]; then \
		install -m 0600 ./.env.example "$(XDG_CONFIG_HOME)/quasarank/.env"; \
		echo "Initialized $(XDG_CONFIG_HOME)/quasarank/.env (mode 0600)"; \
	else \
		echo "Preserved existing $(XDG_CONFIG_HOME)/quasarank/.env"; \
	fi; \
	echo "Installed $(BINDIR)/quasarank"

uninstall:
	@set -euo pipefail; \
	bin_path="$(BINDIR)/quasarank"; \
	target_bin="$$(readlink -f "$$bin_path" 2>/dev/null || printf '%s' "$$bin_path")"; \
	declare -A ancestors=(); \
	cur="$$$$"; \
	while [[ "$$cur" =~ ^[0-9]+$$ ]] && [ "$$cur" -gt 1 ]; do \
		[ -n "$${ancestors[$$cur]+x}" ] && break; \
		ancestors["$$cur"]=1; \
		cur="$$(ps -o ppid= -p "$$cur" 2>/dev/null | tr -d '[:space:]' || true)"; \
	done; \
	matched_pids=(); \
	if [ -d /proc ]; then \
		for pdir in /proc/[0-9]*; do \
			pid="$${pdir#/proc/}"; \
			[ -n "$${ancestors[$$pid]+x}" ] && continue; \
			exe="$$(readlink -f "/proc/$$pid/exe" 2>/dev/null || true)"; \
			exe="$${exe% (deleted)}"; \
			argv0="$$(cat "/proc/$$pid/cmdline" 2>/dev/null | tr '\0' '\n' | sed -n '1p' || true)"; \
			if [ "$$exe" = "$$target_bin" ] || [ "$$argv0" = "$$bin_path" ] || [ "$$argv0" = "$$target_bin" ]; then \
				matched_pids+=("$$pid"); \
			fi; \
		done; \
	else \
		while IFS= read -r line; do \
			pid="$${line%% *}"; \
			rest="$${line#* }"; \
			argv0="$${rest%% *}"; \
			[[ "$$pid" =~ ^[0-9]+$$ ]] || continue; \
			[ -n "$${ancestors[$$pid]+x}" ] && continue; \
			if [ "$$argv0" = "$$bin_path" ] || [ "$$argv0" = "$$target_bin" ]; then \
				matched_pids+=("$$pid"); \
			fi; \
		done < <(ps -eo pid=,args= | sed 's/^[[:space:]]*//'); \
	fi; \
	if [ "$${#matched_pids[@]}" -gt 0 ]; then \
		echo "Stopping running $$bin_path process(es): $${matched_pids[*]}"; \
		for pid in "$${matched_pids[@]}"; do \
			kill -TERM "$$pid" 2>/dev/null || true; \
		done; \
		for _ in $$(seq 1 30); do \
			alive=0; \
			for pid in "$${matched_pids[@]}"; do \
				state="$$(ps -o stat= -p "$$pid" 2>/dev/null | tr -d '[:space:]' || true)"; \
				if [ -n "$$state" ] && [[ "$$state" != Z* ]] && kill -0 "$$pid" 2>/dev/null; then \
					alive=1; \
					break; \
				fi; \
			done; \
			[ "$$alive" -eq 0 ] && break; \
			sleep 0.1; \
		done; \
		for pid in "$${matched_pids[@]}"; do \
			state="$$(ps -o stat= -p "$$pid" 2>/dev/null | tr -d '[:space:]' || true)"; \
			if [ -n "$$state" ] && [[ "$$state" != Z* ]] && kill -0 "$$pid" 2>/dev/null; then \
				kill -KILL "$$pid" 2>/dev/null || true; \
			fi; \
		done; \
	fi; \
	rm -f "$$bin_path"; \
	if [ -n "$(XDG_CACHE_HOME)" ]; then \
		rm -rf "$(XDG_CACHE_HOME)/quasarank"; \
	fi; \
	echo "Uninstalled $$bin_path and removed cache $(XDG_CACHE_HOME)/quasarank"; \
	echo "Preserved config: $(XDG_CONFIG_HOME)/quasarank/.env"; \
	echo "Preserved data:   $(XDG_DATA_HOME)/quasarank"; \
	echo "Run 'make purge' to also remove config and data directories."

purge: uninstall
	@set -euo pipefail; \
	if [ -n "$(XDG_CONFIG_HOME)" ]; then rm -rf "$(XDG_CONFIG_HOME)/quasarank"; fi; \
	if [ -n "$(XDG_DATA_HOME)" ]; then rm -rf "$(XDG_DATA_HOME)/quasarank"; fi; \
	echo "Purged $(XDG_CONFIG_HOME)/quasarank and $(XDG_DATA_HOME)/quasarank"

dev:
	@set -euo pipefail; \
	if [ -z "$${QUASARANK_ENV_FILE:-}" ] && [ -f ./.env.local ]; then \
		export QUASARANK_ENV_FILE=./.env.local; \
	fi; \
	AIR_BIN=""; \
	if command -v air >/dev/null 2>&1; then \
		AIR_BIN="$$(command -v air)"; \
	elif [ -x "$$HOME/go/bin/air" ]; then \
		AIR_BIN="$$HOME/go/bin/air"; \
	fi; \
	cleanup() { \
		trap - INT TERM EXIT; \
		for pid in "$${WEB_PID:-}" "$${BACKEND_PID:-}"; do \
			if [ -n "$$pid" ]; then \
				kill -TERM -- "-$$pid" 2>/dev/null || kill -TERM "$$pid" 2>/dev/null || true; \
			fi; \
		done; \
		wait "$${WEB_PID:-}" 2>/dev/null || true; \
		wait "$${BACKEND_PID:-}" 2>/dev/null || true; \
	}; \
	trap cleanup INT TERM EXIT; \
	if [ -n "$$AIR_BIN" ]; then \
		setsid "$$AIR_BIN" -c ./.air.toml & \
	else \
		setsid go run ./cmd/quasarank web --no-open & \
	fi; \
	BACKEND_PID=$$!; \
	setsid npm --prefix ./web run dev & \
	WEB_PID=$$!; \
	wait -n "$${BACKEND_PID}" "$${WEB_PID}"

clean-room-check: license-check
	python3 ./scripts/clean-room-check.py

# Resets the embedded UI placeholders after `make build` (works without git).
restore-ui-placeholders:
	rm -rf ./internal/ui/dist/assets && ./scripts/ui-placeholders.sh
