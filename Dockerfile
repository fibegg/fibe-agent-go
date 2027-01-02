# syntax=docker/dockerfile:1.7

ARG FIBE_CANDIDATE_BUILD=0
ARG FIBE_CLI_VERSION

FROM docker:29.10.2-cli AS docker-tools

FROM node:24-slim AS cli-base

ARG BUILDKIT_INLINE_CACHE=1

RUN rm -f /etc/apt/apt.conf.d/docker-clean && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache

RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/partial/* && \
    apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends python3 make g++ curl ca-certificates && rm -rf /var/lib/apt/lists/*

FROM cli-base AS cli

ARG AGENT_PROVIDER=gemini
ARG BUILDARCH
ARG TARGETARCH

COPY --link package.json ./
COPY --link scripts/install-provider.mjs scripts/provider-versions.json ./scripts/
# On 48-bit ARM hosts, x86 QEMU can place Bun's heap above the x86 JS
# pointer range. Translate those addresses only during the OpenCode install.
RUN --mount=type=cache,target=/root/.npm \
    if [ "$BUILDARCH:$TARGETARCH:$AGENT_PROVIDER" = arm64:amd64:opencode ] && grep -Eq '^[89a-f][[:xdigit:]]{11}-' /proc/self/maps; then \
        export QEMU_GUEST_BASE=0x800000000000; \
    fi; \
    node scripts/install-provider.mjs "$AGENT_PROVIDER"

RUN mkdir -p /usr/local/share/cursor-agent

RUN find /usr/local/lib/node_modules -type f -name "*.map" -delete 2>/dev/null || true

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS go-builder

ARG TARGETARCH

WORKDIR /src

COPY --link go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    /usr/local/go/bin/go mod download

COPY --link cmd ./cmd
COPY --link internal ./internal

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH="${TARGETARCH:-$(/usr/local/go/bin/go env GOARCH)}" \
    /usr/local/go/bin/go build -trimpath -ldflags="-s -w" -o /out/fibe-agent ./cmd/fibe-agent

# The SPA contains only static assets. Keep Bun, Nx and their native
# install scripts on the builder CPU even when the image target differs.
FROM --platform=$BUILDPLATFORM oven/bun:1.5.0-slim AS chat-bun
FROM --platform=$BUILDPLATFORM node:24-slim AS builder
COPY --link --from=chat-bun /usr/local/bin/bun /usr/local/bin/bun

ARG BUILDKIT_INLINE_CACHE=1
ARG NPM_CONFIG_JOBS
ARG NX_PARALLEL

WORKDIR /app

COPY --link package.json bun.lock package-lock.json* nx.json tsconfig.base.json tsconfig.json eslint.config.mjs vitest.workspace.ts ./
COPY --link apps/chat/package.json apps/chat/
COPY --link apps/e2e-api/package.json apps/e2e-api/
COPY --link apps/e2e-chat/package.json apps/e2e-chat/

RUN --mount=type=cache,target=/root/.bun/install/cache \
    NPM_CONFIG_JOBS="${NPM_CONFIG_JOBS:-$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)}" && \
    npm_config_jobs="${NPM_CONFIG_JOBS}" bun install

COPY --link apps/chat apps/chat
COPY --link apps/e2e-api apps/e2e-api
COPY --link apps/e2e-chat apps/e2e-chat
COPY --link shared shared

ENV CI=true \
    NX_DAEMON=false \
    VITE_THEME_SOURCE=frame \
    VITE_HIDE_THEME_SWITCH=true

RUN --mount=type=cache,target=/app/.nx/cache \
    NX_PARALLEL="${NX_PARALLEL:-$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)}" && \
    npx nx run chat:build

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS gitea-mcp

ARG TARGETARCH

ARG GITEA_MCP_VERSION=1.14.0

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH="$TARGETARCH" /usr/local/go/bin/go install "gitea.com/gitea/gitea-mcp@v${GITEA_MCP_VERSION}" && \
    if [ -f "/go/bin/linux_${TARGETARCH}/gitea-mcp" ]; then mv "/go/bin/linux_${TARGETARCH}/gitea-mcp" /go/bin/gitea-mcp; fi && \
    test -x /go/bin/gitea-mcp

FROM node:24-slim AS runtime-packages

ARG BUILDKIT_INLINE_CACHE=1
ARG GITHUB_MCP_VERSION=2.4.2
ARG NPM_CONFIG_JOBS

RUN rm -f /etc/apt/apt.conf.d/docker-clean && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache

# Unconditional packages: cached across all provider variants
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/partial/* && \
    apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    dumb-init bash curl procps git \
    vim-tiny nano tmux rsync netcat-openbsd iputils-ping dnsutils \
    git-lfs pkg-config openssl xz-utils lsof yq \
    postgresql-client redis-tools default-mysql-client \
    jq less tree wget zip unzip openssh-client \
    python3 python3-pip python3-venv python-is-python3 \
    ripgrep fd-find \
    make file patch \
    ca-certificates \
    sqlite3 pandoc htop strace \
    imagemagick tesseract-ocr tesseract-ocr-eng ffmpeg ghostscript \
    poppler-utils qpdf pdfgrep mupdf-tools \
    build-essential \
    && rm -rf /var/lib/apt/lists/* \
    && ln -sf /usr/bin/fdfind /usr/local/bin/fd

ENV EDITOR=vim VISUAL=vim

# Match Docker CLI/plugin versions using the official multi-arch CLI image.
COPY --link --from=docker-tools /usr/local/bin/docker /usr/local/bin/docker
COPY --link --from=docker-tools /usr/local/libexec/docker/cli-plugins/ /usr/local/lib/docker/cli-plugins/

ENV COREPACK_HOME=/usr/local/share/corepack
RUN npm install -g corepack@0.37.0 \
    && corepack enable pnpm \
    && corepack prepare pnpm@10.34.10 --activate \
    && pnpm --version \
    && chown -R node:node /usr/local/share/corepack

# The apt repository retains only its current version. Use immutable release
# archives so the exact GitHub CLI pin remains rebuildable after a new release.
COPY scripts/github-release.sh /usr/local/bin/github-release.sh
RUN --mount=type=secret,id=gh_token,required=true set -eu; \
    case "$(dpkg --print-architecture)" in \
      amd64) GH_ARCH=amd64; GH_SHA256=09e70fd99387e52be0194131aafbac111d3404970ccc0a936f77654bba5f691e ;; \
      arm64) GH_ARCH=arm64; GH_SHA256=46bb1b078dc84ce817b6a14dc1eeb3e1d7c7e6c16f61a84b73ed8a2f4466df02 ;; \
      *) echo "Unsupported GitHub CLI architecture" >&2; exit 1 ;; \
    esac; \
    github-release.sh --asset cli/cli v2.108.0 "gh_2.108.0_linux_${GH_ARCH}.tar.gz" /tmp/gh.tar.gz; \
    printf '%s  /tmp/gh.tar.gz\n' "$GH_SHA256" | sha256sum --check --strict -; \
    tar -xzf /tmp/gh.tar.gz --strip-components=2 -C /usr/local/bin "gh_2.108.0_linux_${GH_ARCH}/bin/gh"; \
    rm /tmp/gh.tar.gz; \
    gh --version

# Official GitHub MCP server. `mcp-github` is kept as a compatibility wrapper
# for the MCP config currently emitted by Fibe.
RUN --mount=type=secret,id=gh_token,required=true ARCH=$(uname -m) && \
    if [ "$ARCH" = "x86_64" ]; then GITHUB_MCP_ARCH="x86_64"; \
    elif [ "$ARCH" = "aarch64" ]; then GITHUB_MCP_ARCH="arm64"; \
    else echo "Unsupported GitHub MCP architecture: $ARCH" >&2; exit 1; fi && \
    github-release.sh --asset github/github-mcp-server "v${GITHUB_MCP_VERSION}" \
      "github-mcp-server_Linux_${GITHUB_MCP_ARCH}.tar.gz" github-mcp-server.tgz && \
    tar -xzf github-mcp-server.tgz -C /usr/local/bin github-mcp-server && \
    rm -f github-mcp-server.tgz && \
    chmod +x /usr/local/bin/github-mcp-server && \
    printf '#!/bin/sh\nexec /usr/local/bin/github-mcp-server stdio "$@"\n' > /usr/local/bin/mcp-github && \
    chmod +x /usr/local/bin/mcp-github

COPY --link --from=gitea-mcp /go/bin/gitea-mcp /usr/local/bin/gitea-mcp

COPY --link --from=ghcr.io/astral-sh/uv:0.14.0 /uv /uvx /usr/local/bin/

ENV DENO_INSTALL=/usr/local
RUN --mount=type=secret,id=gh_token,required=true set -eu; \
    github-release.sh --asset denoland/deno v2.9.10 "deno-$(uname -m)-unknown-linux-gnu.zip" /tmp/deno.zip; \
    unzip -oq /tmp/deno.zip -d /usr/local/bin; rm /tmp/deno.zip; deno --version

WORKDIR /app

# Global developer CLI helpers (zero /app/node_modules runtime overhead).
RUN --mount=type=cache,target=/root/.npm \
    npm install -g node-gyp@13.2.0 mcp-remote@0.19.1

# Install the default npm MCP servers from the runtime lockfile before Playwright
# browser setup so bundled Chromium always matches @playwright/mcp's exact Playwright build.
COPY --link scripts/default-mcp/package.json scripts/default-mcp/package-lock.json /usr/local/lib/fibe/default-mcp/
RUN --mount=type=cache,target=/root/.npm \
    npm ci --prefix /usr/local/lib/fibe/default-mcp --omit=dev --ignore-scripts --no-audit --no-fund && \
    for server in context7-mcp playwright-mcp; do \
        ln -s "/usr/local/lib/fibe/default-mcp/node_modules/.bin/$server" "/usr/local/bin/$server" && \
        test -x "/usr/local/bin/$server" || exit 1; \
    done
ENV FIBE_DEFAULT_MCP_BIN_DIR=/usr/local/bin

# System libraries and Chrome channel required by Playwright. Install this as
# root at build time so non-root agent sessions do not try to elevate later.
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/partial/* && \
    DEBIAN_FRONTEND=noninteractive /usr/local/lib/fibe/default-mcp/node_modules/.bin/playwright install-deps chromium && \
    if [ "$(dpkg --print-architecture)" = "amd64" ]; then \
        DEBIAN_FRONTEND=noninteractive /usr/local/lib/fibe/default-mcp/node_modules/.bin/playwright install chrome; \
    else \
        apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends chromium && \
        mkdir -p /opt/google/chrome && \
        ln -sf /usr/bin/chromium /opt/google/chrome/chrome && \
        ln -sf /usr/bin/chromium /usr/local/bin/google-chrome; \
    fi && \
    /opt/google/chrome/chrome --version && \
    rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/partial/*

COPY --link scripts/chrome-sandbox-wrapper.sh /usr/local/share/fibe/chrome-sandbox-wrapper.sh
RUN set -eu; \
    command -v unshare >/dev/null; \
    for browser in /usr/bin/chromium /opt/google/chrome/chrome; do \
      if [ -e "$browser" ]; then \
        mv "$browser" "$browser.real"; \
        install -m 755 /usr/local/share/fibe/chrome-sandbox-wrapper.sh "$browser"; \
      fi; \
    done; \
    /opt/google/chrome/chrome --version

ENV CHROME_BIN=/opt/google/chrome/chrome \
    GOOGLE_CHROME_BIN=/opt/google/chrome/chrome

# Ensures su/sudo sessions inherit high nofile: prevents EMFILE in dev mode
RUN mkdir -p /etc/security/limits.d \
    && printf "*  soft  nofile  1048576\n*  hard  nofile  1048576\n" > /etc/security/limits.d/99-nofile.conf

RUN mkdir -p /app/data /app/playground /home/node/.cache \
    && chown -R node:node /app/data /app/playground /home/node/.cache

RUN git config --system --add safe.directory "*"

# Keep bundled Chromium outside the Agent's /home/node volume.
RUN PLAYWRIGHT_BROWSERS_PATH=/usr/local/share/ms-playwright \
        /usr/local/lib/fibe/default-mcp/node_modules/.bin/playwright install chromium && \
    chmod -R a+rX /usr/local/share/ms-playwright

USER node

# Verify Chrome is usable as the runtime user.
RUN /opt/google/chrome/chrome --version

USER root

COPY --link scripts/mcp-remote-wrapper.sh /usr/local/bin/mcp-remote-wrapper
RUN chmod +x /usr/local/bin/mcp-remote-wrapper

COPY --link docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod +x /usr/local/bin/docker-entrypoint.sh

COPY --link mode /app/mode
RUN chmod +x /app/mode

COPY --link scripts/provider-versions.json /usr/local/share/fibe/provider-versions.json
COPY --link scripts/install-fibe.sh /usr/local/bin/install-fibe.sh
RUN chmod +x /usr/local/bin/install-fibe.sh

# vim-tiny exposes vi/vim.tiny; EDITOR=vim also needs the usual command name.
RUN ln -s /usr/bin/vim.tiny /usr/local/bin/vim

FROM runtime-packages AS runtime-cli-0
ARG FIBE_CLI_VERSION
ARG FIBE_SDK_SHA
ARG FIBE_CLI_ARCHIVE_SHA256_AMD64
ARG FIBE_CLI_ARCHIVE_SHA256_ARM64
ARG FIBE_CLI_ASSET_ID_AMD64
ARG FIBE_CLI_ASSET_ID_ARM64
ARG TARGETARCH
RUN --mount=type=secret,id=gh_token,required=true set -eu; \
    case "$TARGETARCH" in \
      amd64) archive_sha="$FIBE_CLI_ARCHIVE_SHA256_AMD64"; asset_id="$FIBE_CLI_ASSET_ID_AMD64" ;; \
      arm64) archive_sha="$FIBE_CLI_ARCHIVE_SHA256_ARM64"; asset_id="$FIBE_CLI_ASSET_ID_ARM64" ;; \
      *) echo "Unsupported Fibe CLI platform: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    test -n "$archive_sha" || { echo "Resolve the Fibe SDK release with scripts/ci/cli-build.mjs before building" >&2; exit 1; }; \
    FIBE_CLI_ASSET_ID="$asset_id" FIBE_CLI_ARCHIVE_SHA256="$archive_sha" /usr/local/bin/install-fibe.sh; \
    /usr/local/bin/fibe version; \
    /usr/local/bin/fibe local playgrounds --help >/dev/null
LABEL gg.fibe.cli.version=$FIBE_CLI_VERSION \
    gg.fibe.cli.sdk.sha=$FIBE_SDK_SHA \
    gg.fibe.cli.archive.amd64.sha256=$FIBE_CLI_ARCHIVE_SHA256_AMD64 \
    gg.fibe.cli.archive.arm64.sha256=$FIBE_CLI_ARCHIVE_SHA256_ARM64

FROM runtime-packages AS runtime-cli-1
ARG FIBE_CLI_VERSION
ARG FIBE_CLI_BINARY_SHA256
ARG FIBE_SDK_SHA
COPY --link .candidate-cli/fibe /usr/local/bin/fibe
RUN set -eu; \
    printf '%s\n' "$FIBE_CLI_VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+-[0-9A-Za-z]'; \
    printf '%s\n' "$FIBE_SDK_SHA" | grep -Eq '^[0-9a-f]{40}$'; \
    printf '%s  /usr/local/bin/fibe\n' "$FIBE_CLI_BINARY_SHA256" | sha256sum --check --strict -; \
    chmod 755 /usr/local/bin/fibe; \
    test "$(/usr/local/bin/fibe version | awk 'NR==1 {print $2}')" = "$FIBE_CLI_VERSION"; \
    /usr/local/bin/fibe local playgrounds --help >/dev/null
ENV FIBE_CANDIDATE_BUILD=1 \
    FIBE_CANDIDATE_CLI_VERSION=$FIBE_CLI_VERSION
LABEL gg.fibe.cli.version=$FIBE_CLI_VERSION \
    gg.fibe.cli.sdk.sha=$FIBE_SDK_SHA \
    gg.fibe.cli.binary.sha256=$FIBE_CLI_BINARY_SHA256

FROM runtime-cli-${FIBE_CANDIDATE_BUILD} AS runtime-base

COPY --link --from=oven/bun:1.5.0-slim /usr/local/bin/bun /usr/local/bin/bun

FROM runtime-base

ARG BUILDKIT_INLINE_CACHE=1
ARG AGENT_PROVIDER=gemini

RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    if [ "$AGENT_PROVIDER" = "claude_code" ] || [ "$AGENT_PROVIDER" = "claude-code" ] || [ "$AGENT_PROVIDER" = "antigravity" ]; then \
    rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/partial/* && \
    apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    dbus dbus-x11 gnome-keyring libsecret-1-0 \
    && rm -rf /var/lib/apt/lists/*; \
    fi

COPY --link --from=cli /usr/local/lib/node_modules /usr/local/lib/node_modules
COPY --link --from=cli /usr/local/bin /usr/local/bin
COPY --link --from=cli /usr/local/share/cursor-agent /usr/local/share/cursor-agent

# The provider CLI stage inherits node's default docker-entrypoint.sh in
# /usr/local/bin. Re-apply fibe-agent's smart entrypoint after copying CLI bins.
COPY --link docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod +x /usr/local/bin/docker-entrypoint.sh \
    && grep -q "/app/fibe-agent" /usr/local/bin/docker-entrypoint.sh

WORKDIR /app

RUN if [ "$AGENT_PROVIDER" = "cursor" ]; then cursor-agent --version && cursor-agent --help >/dev/null; fi

RUN if [ "$AGENT_PROVIDER" = "gemini" ]; then \
    mkdir -p /home/node/.gemini && chown -R node:node /home/node/.gemini; \
    elif [ "$AGENT_PROVIDER" = "openai_codex" ] || [ "$AGENT_PROVIDER" = "openai-codex" ]; then \
    mkdir -p /home/node/.codex && chown -R node:node /home/node/.codex; \
    elif [ "$AGENT_PROVIDER" = "claude_code" ] || [ "$AGENT_PROVIDER" = "claude-code" ]; then \
    mkdir -p /home/node/.claude && chown -R node:node /home/node/.claude; \
    elif [ "$AGENT_PROVIDER" = "pi" ]; then \
    mkdir -p /home/node/.pi/fibe-agent && chown -R node:node /home/node/.pi; \
    elif [ "$AGENT_PROVIDER" = "opencode" ]; then \
    mkdir -p /home/node/.local/share/opencode && chown -R node:node /home/node/.local; \
    elif [ "$AGENT_PROVIDER" = "cursor" ]; then \
    mkdir -p /home/node/.cursor && chown -R node:node /home/node/.cursor; \
    elif [ "$AGENT_PROVIDER" = "antigravity" ]; then \
    mkdir -p /home/node/.gemini/antigravity-cli && chown -R node:node /home/node/.gemini; \
    fi

# The stock OpenCode and Pi Docker MCP command uses the baked tool and its Python 3.12 runtime.
RUN --mount=type=cache,target=/root/.cache/uv set -eu; \
    if [ "$AGENT_PROVIDER" = "opencode" ] || [ "$AGENT_PROVIDER" = "pi" ]; then \
      version="$(node -p 'require("/usr/local/share/fibe/provider-versions.json").dockerMcp.version')"; \
      UV_PYTHON_INSTALL_DIR=/usr/local/lib/fibe/uv-python UV_TOOL_DIR=/usr/local/lib/fibe/uv-tools UV_TOOL_BIN_DIR=/usr/local/bin \
        uv tool install --managed-python --python 3.12 "mcp-server-docker==$version"; \
      test -x /usr/local/bin/mcp-server-docker; \
    fi

# Agents bind the Host's /opt/fibe over this path, so anything installed
# there disappears at runtime and its /usr/local/bin links dangle.
RUN test ! -e /opt/fibe && test ! -L /opt/fibe || { echo "The image must not install under /opt/fibe (the Host bind)" >&2; exit 1; }

# Single static Go binary + Vite SPA assets (zero /app/node_modules overhead)
COPY --link --from=go-builder /out/fibe-agent ./fibe-agent
COPY --link --from=builder /app/apps/chat/dist ./chat/

# Inject git SHA at the last possible moment so it doesn't bust previous caches
ARG GIT_SHA
ENV GIT_SHA=$GIT_SHA

# Cheap tracked marker for proving a fresh image was produced without
# invalidating dependency or build layers.
COPY --link ci /app/ci

USER node

ENTRYPOINT ["/usr/bin/dumb-init", "--", "/usr/local/bin/docker-entrypoint.sh"]
