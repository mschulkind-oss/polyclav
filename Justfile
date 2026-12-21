default:
    @just --list

setup:
    cargo fetch
    go mod download

build-rust:
    cargo build --release --manifest-path audio-core/Cargo.toml

# The dev auto-reloader (.air.toml) uses this so a Go/Rust save never waits
# on a Next.js export.
# Backend binary only — embeds internal/web/static/app as-is.
build-bin: build-rust
    mkdir -p bin
    go build -o bin/polyclav ./cmd/polyclav

# Without pnpm (e.g. a no-Node release box) falls back to the committed
# export with a warning instead of failing.
# Refresh the embedded web export from the web/ sources on disk.
web-sync:
    @if command -v pnpm >/dev/null 2>&1; then \
        if [ ! -d web/node_modules ]; then (cd web && pnpm install --frozen-lockfile); fi; \
        just web-build; \
    else \
        echo "warning: pnpm not found — using the committed web export (may be stale)"; \
    fi

# Everything-fresh build: web export rebuilt from disk, then the binary embeds it.
build: web-sync build-bin

format:
    cargo fmt --manifest-path audio-core/Cargo.toml
    go fmt ./...

lint: build-rust
    cargo clippy --manifest-path audio-core/Cargo.toml --all-targets -- -D warnings
    go vet ./...

lint-ci: build-rust
    cargo fmt --manifest-path audio-core/Cargo.toml --check
    cargo clippy --manifest-path audio-core/Cargo.toml --all-targets -- -D warnings
    # gofmt is a filesystem walker (ignores .gitignore), so scope it to the
    # project's Go source dirs — avoids descending into .yolo/, .gocache/,
    # vendored module caches with intentionally-malformed testdata, etc.
    # Print the offending files on failure (don't swallow them in $()).
    @bad="$(gofmt -l cmd internal)"; if [ -n "$bad" ]; then echo "gofmt needs formatting:"; echo "$bad"; exit 1; fi
    go vet ./...

test *args: build-rust
    cargo test --manifest-path audio-core/Cargo.toml {{args}}
    go test ./... {{args}}
    sh scripts/test-changelog-section.sh
    @if command -v python3 >/dev/null 2>&1; then python3 scripts/test_build_wheel.py && python3 scripts/test_launchkey_mk4_inventory.py && python3 scripts/test_dev_log.py && python3 scripts/test_ci_export.py; else echo "warning: python3 not found — skipping Python script tests"; fi

# Local dev gate: format → lint → test → build everything.
check: format lint test
    # `go build ./...` catches cgo link errors `go test` misses: test only
    # links packages with test files, so missing system libs (-lsfizz,
    # -lasound) slip past the gate otherwise.
    go build ./...

check-ci: lint-ci test
    go build ./...

done: check-ci
    @git status --porcelain | tee /dev/stderr | (read -r line && echo "working tree dirty — commit or revert before calling done" && exit 1) || true

run *args: build
    ./bin/polyclav {{args}}

#   daemon — air rebuilds (just build-bin) + restarts on go/rs/toml/h saves
#   web    — next dev with HMR on :5100 under hivemind, /api/* proxied to
#            the daemon :8666 (hivemind base 5000 + one 100 step)
# Browse http://localhost:5100/app/ (mockup playground: /app/mockup/).
# Note: / intentionally 404s because Next uses basePath /app; open /app/.
# ⚠ :8666 is the daemon's own port — it serves the web build EMBEDDED at
#   compile time and NEVER auto-reloads. If "nothing reloads", check you're
#   on :5100, not :8666.
# air is mise-pinned (mise.toml "go:github.com/air-verse/air"): on a fresh
# checkout the shim exists but errors until `mise install` runs. If air dies
# at startup, hivemind takes next dev down with it — so pre-flight both tools
# and fail loudly instead of flashing a dead hivemind.
# Auto-reloading dev loop for both halves (hivemind runs Procfile.dev).
dev host="" port="":
    #!/usr/bin/env bash
    set -euo pipefail
    h="{{host}}"
    p="{{port}}"
    if [ -z "$p" ]; then
        p="${PORT:-${WK_PORT:-5100}}"
    fi
    if [ -z "$h" ]; then
        if [ -n "${HOST:-}" ]; then
            h="$HOST"
        elif [ -n "${YOLO_VERSION:-}" ] || [ -f /run/.containerenv ]; then
            h="0.0.0.0"
        else
            h="127.0.0.1"
        fi
    fi
    export HOST="$h"
    export PORT="$p"
    if ! air -v >/dev/null 2>&1; then
        echo "air is missing or its mise shim errors — trying 'mise install' once ..."
        command -v mise >/dev/null 2>&1 && mise install
        if ! air -v >/dev/null 2>&1; then
            echo "error: air still unusable — fix with: mise install  (or: go install github.com/air-verse/air@latest)"
            exit 1
        fi
    fi
    if ! command -v hivemind >/dev/null 2>&1; then
        echo "error: hivemind not found — install it (nix profile install nixpkgs#hivemind / brew install hivemind / go install github.com/DarthSim/hivemind@latest)"
        exit 1
    fi
    echo "────────────────────────────────────────────────────────────────────"
    echo "  dev UI:   http://${h}:${p}/app/   (hivemind web PORT=${p}; mockup at /app/mockup/)"
    echo "            / intentionally 404s because Next uses basePath /app"
    echo "  WARNING:  :8666 serves the daemon's EMBEDDED web build — it does"
    echo "            NOT auto-reload. Always browse :${p} during just dev."
    echo "────────────────────────────────────────────────────────────────────"
    exec python3 scripts/dev_log.py hivemind Procfile.dev

# Build and install both binaries to PREFIX/bin (default ~/.local/bin).
# Override the location with `PREFIX=/usr/local just install`.
PREFIX := env_var_or_default("PREFIX", env_var("HOME") / ".local")

install: build
    @if [ -n "${YOLO_VERSION:-}" ] || [ -f /run/.containerenv ]; then echo "error: refusing to install inside a jail — run 'just install' on the host" >&2; exit 1; fi
    mkdir -p {{PREFIX}}/bin
    install -m 0755 bin/polyclav {{PREFIX}}/bin/polyclav
    # polyclav-components isn't part of `build`, so build it here too.
    go build -o bin/polyclav-components ./cmd/polyclav-components
    install -m 0755 bin/polyclav-components {{PREFIX}}/bin/polyclav-components
    @echo "installed polyclav + polyclav-components → {{PREFIX}}/bin"
    @echo "(make sure {{PREFIX}}/bin is on your PATH)"

# Download all soundfont packs into ~/.local/share/polyclav/soundfonts/.
bootstrap *args: build
    # Idempotent — re-running skips packs already on disk. Pass `-y` to
    # accept licenses non-interactively, or `--dest <path>` to override.
    ./bin/polyclav bootstrap {{args}}

# Versionless release entrypoint: derives the version from CHANGELOG.md's newest
# dated section, verifies the clean tree is on origin/main and the changelog
# section passes scripts/changelog-section.sh, and dispatches release-request.yml
# for the exact HEAD SHA (docs/reference/release-process.md).
release *args:
    #!/usr/bin/env bash
    set -euo pipefail
    if [ -n {{ quote(args) }} ]; then
        if v="$(sh scripts/release-version.sh 2>/dev/null)"; then
            echo "error: 'just release' takes no version; it releases $v from CHANGELOG.md — run 'just release' with no argument." >&2
        else
            echo "error: 'just release' takes no version; it reads it from CHANGELOG.md's newest dated section — run 'just release' with no argument." >&2
        fi
        exit 2
    fi
    if ! v="$(sh scripts/release-version.sh)"; then
        echo "  No release request was sent." >&2
        exit 1
    fi
    echo "Releasing v$v, CHANGELOG.md's newest dated section."
    if [ -n "$(git status --porcelain)" ]; then
        echo "error: the working tree is dirty — commit or stash first. No release request was sent." >&2
        git status --short >&2
        exit 1
    fi
    sha="$(git rev-parse HEAD)"
    if ! git fetch --quiet --prune origin main; then
        echo "error: could not refresh origin/main — restore connectivity and retry. No release request was sent." >&2
        exit 1
    fi
    if ! git merge-base --is-ancestor "$sha" FETCH_HEAD; then
        echo "error: HEAD ($sha) is not contained in origin/main — push/merge this exact commit first." >&2
        exit 1
    fi
    if ! refs="$(git ls-remote origin "refs/tags/v$v" "refs/tags/v$v^{}")"; then
        echo "error: could not ask origin whether v$v is already tagged. No release request was sent." >&2
        exit 1
    fi
    if [ -n "$refs" ]; then
        peeled="$(printf '%s\n' "$refs" | awk -v ref="refs/tags/v$v^{}" '$2 == ref { print $1 }')"
        if [ "$peeled" = "$sha" ]; then
            echo "v$v is already tagged at HEAD ($sha); requesting it again to resume publication."
        elif [ "$(sh scripts/release-version.sh --unreleased)" = content ]; then
            echo "error: v$v is already tagged at ${peeled:-unknown}, and [Unreleased] holds the changes since — rename '## [Unreleased]' to '## [X.Y.Z] - $(date -u +%Y-%m-%d)', commit, and retry." >&2
            exit 1
        else
            echo "error: v$v is already tagged at ${peeled:-unknown} and [Unreleased] is empty — nothing new to release." >&2
            exit 1
        fi
    fi
    if ! sh scripts/changelog-section.sh "$v" >/dev/null; then
        echo "error: CHANGELOG.md has no usable section for $v. No release request was sent." >&2
        exit 1
    fi
    repo="$(sh scripts/github-repo-of.sh 2>/dev/null || true)"
    if ! gh workflow run release-request.yml ${repo:+--repo "$repo"} --ref main -f "version=$v" -f "sha=$sha"; then
        echo "error: could not submit the release request for v$v @ $sha." >&2
        exit 1
    fi
    echo "Dispatched release-request.yml for v$v @ $sha."

clean:
    cargo clean --manifest-path audio-core/Cargo.toml
    rm -rf bin .gocache web/.next-build

# Drop a default soundfont into soundfonts/ for dev. FreePats is small and
# public-domain. URL is configurable. Override SOUNDFONT_URL / SOUNDFONT_FILE
# to grab something bigger (e.g. Salamander Grand Piano SF2).
SOUNDFONT_URL  := "https://freepats.zenvoid.org/Piano/SF/freepats-acoustic-grand-piano-20211029.sf2"
SOUNDFONT_FILE := "freepats-acoustic-grand-piano.sf2"

# ---- web dashboard (web/ — Next.js static export, docs/WEB_UI.md) ---------
# web-check is deliberately NOT part of `check`: web checks run only when
# web/ changed (docs/WEB_UI.md §Decisions #5). Run it by hand (or in a
# path-filtered CI job) whenever you touch web/.

web-setup:
    cd web && pnpm install

# Dev loop: next dev directly uses Next's default :3000 and proxies /api/*
# to the daemon on :8666 (next.config.ts rewrites). Under `just dev`,
# hivemind injects PORT=5100 for the second Procfile process instead.
web-dev:
    cd web && pnpm dev

# Build the static export into web/.next-build (isolated from next dev's
# web/.next cache) and refresh the embedded copy. The copy under
# internal/web/static/app/ is COMMITTED so `go build` needs no node.
web-build:
    rm -rf web/.next-build web/out
    cd web && pnpm build
    rm -rf internal/web/static/app
    mkdir -p internal/web/static/app
    cp -a web/.next-build/. internal/web/static/app/

web-check:
    cd web && pnpm exec biome ci . && pnpm exec tsc --noEmit

# Web unit/component tests (vitest) — run whenever you touch web/.
web-test:
    cd web && pnpm test

fetch-soundfont:
    mkdir -p soundfonts
    @if [ -f soundfonts/{{SOUNDFONT_FILE}} ]; then \
        echo "already have soundfonts/{{SOUNDFONT_FILE}}"; \
    else \
        echo "fetching {{SOUNDFONT_URL}} …"; \
        curl -fL --retry 3 -o soundfonts/{{SOUNDFONT_FILE}} {{SOUNDFONT_URL}} \
            || { echo "fetch failed — drop any SF2 at soundfonts/{{SOUNDFONT_FILE}} and re-run"; exit 1; }; \
    fi
    @echo "to use: in config.toml set [soundfont] path = \"$PWD/soundfonts/{{SOUNDFONT_FILE}}\""
