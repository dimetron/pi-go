# Multi-stage OCI image for pi-go as a kagent Substrate harness runtime.
#
# The image runs `pi a2a`, an HTTP+gRPC A2A server that satisfies the kagent
# v2 runtime contract:
#   - JSON-RPC A2A + gRPC A2A on $PORT (default 80, kagent compiler sets PORT=80)
#   - agent card at /.well-known/agent-card.json (from KAGENT_AGENT_CARD_JSON
#     when the compiler injects it)
#   - readiness at /readyz on :8081 (Substrate ActorTemplate probe)
#   - durable pi state below /data (Substrate durable dir mount)
#
# The final stage is `FROM scratch` plus a minimal root filesystem: the few
# Wolfi packages listed below, arkade, and pi. It is not a bare-binary image,
# because the agent's bash, git and grep tools run real programs. There is no
# package manager, compiler, Go toolchain or Python in it.
#
# Build for linux/amd64 and linux/arm64 (Substrate worker nodes are arm64 in
# the local Kind setup; release publishes both), run as non-root, no cgo
# (default build is pure Go; ORT acceleration is opt-in and not needed for the
# harness).
#
#   docker build -f specs/kagent/Dockerfile -t localhost:5001/dimetron/pi-go-kagent:dev .
#   docker tag ... and push by digest.
#
# With buildx, pass --platform linux/amd64,linux/arm64; TARGETARCH selects the
# pi binary and the arkade asset per architecture.
#
# Every `ARG TARGETARCH` below is declared WITHOUT a default, and has to stay
# that way. BuildKit supplies TARGETARCH per platform, but a default written in
# a stage wins over it: `ARG TARGETARCH=arm64` made the linux/amd64 variant
# ship arm64 pi and arkade binaries. The build still passed, because the release
# workflow's QEMU ran them, and the image then failed on a real amd64 worker
# with an exec format error. Plain `docker build` needs no default either:
# BuildKit sets TARGETARCH to the host architecture. The last RUN in this file
# fails the build if a binary's architecture and the image's disagree.

# syntax=docker/dockerfile:1

# Go cross-compiles, so this stage runs on the build host's own platform
# instead of under QEMU.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS build
WORKDIR /src

# Cache module downloads first.
COPY go.mod go.sum ./
COPY third_party/acp-go-sdk ./third_party/acp-go-sdk
COPY third_party/go-ordered-map ./third_party/go-ordered-map
RUN go mod download

# Build the pure-Go pi binary for the target architecture. TARGETARCH is set
# by BuildKit; no default, see the note at the top of this file.
ARG TARGETARCH
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/pi ./cmd/pi

# Assemble the root filesystem of the final image in /rootfs.
#
# Which base is most secure? Whatever the base, the final image runs as
# non-root and has no package manager or compiler; the base decides how many
# known CVEs its packages carry. Measured with grype on 2026-12-30 (arm64, the
# same tools in both, without gh, distinct CVEs in OS packages):
#   Wolfi:        3 High, 4 Medium   63.8 MB compressed, rolling, glibc
#   Alpine 3.24: 17 High, 6 Medium   47.9 MB compressed, versioned, musl
# Wolfi is used because it carries fewer known CVEs; Alpine is the smaller
# alternative. Most of Alpine's count is curl, matched by version number only,
# so it may include false positives. Rescan before relying on these numbers:
# they age quickly.
#
# Wolfi is a rolling distribution: a rebuild takes whatever versions are current
# that day, which is how fixes arrive. A deployment stays fixed because it pins
# the image digest.
FROM cgr.dev/chainguard/wolfi-base:latest AS rootfs
USER root

# Runtime tools pi-go's agent calls. Nothing can be installed with a package
# manager at runtime, so what the agent is expected to have must be here:
#   bash                   — the bash tool runs `bash -c`
#   git                    — clone repos, git diff/log/status tools
#   gh                     — GitHub CLI; it runs git for clone and checkout
#   ripgrep                — `rg`, used by the grep tool
#   curl, wget             — fetch tarballs and API payloads
#   jq                     — JSON manipulation
#   xz                     — .tar.xz archives
#   ca-certificates-bundle — TLS roots for pi, git, gh, curl and arkade
#   busybox                — sh, find, grep, sed, awk, tar, unzip, vi, ...
RUN apk add --no-cache --initdb --root /rootfs \
        --keys-dir /etc/apk/keys \
        --repositories-file /etc/apk/repositories \
        bash \
        busybox \
        ca-certificates-bundle \
        curl \
        gh \
        git \
        jq \
        ripgrep \
        wget \
        wolfi-baselayout \
        xz \
    && echo 'pi:x:10001:10001:pi:/data:/bin/bash' >> /rootfs/etc/passwd \
    && echo 'pi:x:10001:' >> /rootfs/etc/group \
    && install -d -o 10001 -g 10001 /rootfs/data

# arkade CLI: lets the agent fetch more CLIs (kubectl, helm, ...) where its
# egress policy allows the download. Pinned to a release and checked against
# the SHA-256 that release publishes (<asset>.sha256); bump the three ARGs
# together.
#
# arkade publishes one binary per architecture: `arkade` (x86_64/amd64) and
# `arkade-arm64`. TARGETARCH is set by BuildKit; no default, see the note at
# the top of this file.
ARG ARKADE_VERSION=0.12.3
ARG ARKADE_SHA256_AMD64=6f90d0e822a17b0849c913ab1d5aacd1e11775d472ddadc9d1974796aea834ee
ARG ARKADE_SHA256_ARM64=4e4c9f38155265a88a67b29e740ec12bad97cfe1d9ce122f379f5d7c2622162f
ARG TARGETARCH
RUN set -eu; \
    case "${TARGETARCH}" in \
        amd64) asset=arkade; sha="${ARKADE_SHA256_AMD64}" ;; \
        arm64) asset=arkade-arm64; sha="${ARKADE_SHA256_ARM64}" ;; \
        *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    apk add --no-cache curl; \
    mkdir -p /rootfs/usr/local/bin; \
    curl -fsSL -o /rootfs/usr/local/bin/arkade \
        "https://github.com/alexellis/arkade/releases/download/${ARKADE_VERSION}/${asset}"; \
    echo "${sha}  /rootfs/usr/local/bin/arkade" | sha256sum -c -; \
    chmod 0755 /rootfs/usr/local/bin/arkade

FROM scratch
COPY --from=rootfs /rootfs/ /

# scratch supplies no PATH, so set all of it. The last entry is where
# `arkade get` puts its downloads.
ENV PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/data/.arkade/bin

USER pi

WORKDIR /data

# Everything pi keeps under ~/.pi-go — the memory store, logs — has to land
# on the durable mount, or an actor that Substrate checkpoints and restores
# elsewhere, or replaces outright, comes back with no record of its
# conversations. HOME is the knob that state hangs off.
ENV HOME=/data

# HOME alone is not enough, because /data is not always ours to write.
#
# /data is a Substrate DurableDir volume. Snapshots taken before this image
# switched to a non-root USER kept /data/.pi-go root-owned, and a restore
# re-applies the modes the snapshot recorded. This process runs as 10001, so
# every session inheriting such a snapshot fails the moment pi opens the
# store:
#
#   creating session dir: mkdir /data/.pi-go/sessions/<id>: permission denied
#
# Sessions go under /data/sessions instead: a directory pi creates itself, on
# the 0777 durable mount, so no inherited tree can deny it. This is the
# documented purpose of the override -- see sessionsDir() in internal/cli,
# which exists for "a server whose home is not durable storage". The memory
# store stays on HOME and degrades independently.
ENV PI_SESSIONS_DIR=/data/sessions
COPY --from=build /out/pi /usr/local/bin/pi

# Fail the build if a baked tool does not start (a missing shared library, say)
# or was built for a different architecture than this image. Starting it does
# not prove the architecture: under the release workflow's QEMU an arm64 binary
# runs fine inside the amd64 variant. So also read each ELF header's e_machine
# field (2 bytes at offset 18: 3e 00 is x86-64, b7 00 is aarch64) and compare it
# with the architecture apk recorded for the root filesystem, which does not
# depend on TARGETARCH being right.
RUN set -eu; \
    arch="$(cat /etc/apk/arch)"; \
    case "${arch}" in \
        x86_64) want="3e 00" ;; \
        aarch64) want="b7 00" ;; \
        *) echo "unsupported image architecture: ${arch}" >&2; exit 1 ;; \
    esac; \
    for tool in pi arkade bash git gh rg curl wget jq xz busybox; do \
        bin="$(command -v "${tool}")"; \
        got="$(od -An -tx1 -j18 -N2 "${bin}" | tr -s ' ' | sed 's/^ //; s/ $//')"; \
        if [ "${got}" != "${want}" ]; then \
            echo "${bin}: ELF machine '${got}', want '${want}' for ${arch}" >&2; \
            exit 1; \
        fi; \
    done; \
    for tool in pi bash git gh rg curl wget jq xz; do "${tool}" --version >/dev/null; done; \
    arkade version >/dev/null; \
    echo "all baked binaries start and match ${arch}"

# A2A HTTP/gRPC port (kagent compiler sets PORT=80; readyz stays 8081).
EXPOSE 80 8081

ENV PORT=80

ENTRYPOINT ["pi", "a2a"]
