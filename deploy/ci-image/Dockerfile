# deploy/ci-image/Dockerfile
#
# The CI image of the forge pipeline for git-ai itself (the server, the
# clients and the tools — this repository). ubuntu:24.04 base, the
# distribution the server deploys on, with:
#
#   - the Go toolchain matching go.mod (1.26.0), staged from the host by
#     deploy/ci-image/build.sh (a download is not assumed) — and the proxy
#     the mirror chain actually reaches (goproxy.cn), so module downloads
#     resolve through the working mirror instead of the unreachable default
#   - the build toolchain of the bundled Git (meson, ninja, make, gcc and
#     the libcurl/pcre2/zlib/ssl/expat/gettext dependencies)
#   - postgresql-16 — the DSN tests connect through libpq; the pipeline
#     starts it with `service postgresql start`
#   - the graft CLI, statically linked and baked in at image build time
#   - the quality gates (ole-utils-ci and gomut), baked in at image build
#     time, so a gates step can run without a runtime download — and the
#     two host tools the gates shell out to (rg for measure.sh, jq for
#     gomut-gate.sh), so the gates step does not fail on a missing binary
#   - a warm Go module cache for the repository (go mod download)
#
# Build it via deploy/ci-image/build.sh — the context staging (the host's
# Go tree, the graft/gate binaries, the dependency files) lives there.

FROM ubuntu:24.04

# Point apt at a mirror that actually answers from this network — the
# default archives are unreachable from the runner. ustc mirrors the whole
# pocket (noble, noble-updates, noble-backports, noble-security).
RUN printf 'Types: deb\nURIs: http://mirrors.ustc.edu.cn/ubuntu/\nSuites: noble noble-updates noble-backports noble-security\nComponents: main universe restricted multiverse\nSigned-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n' \
        > /etc/apt/sources.list.d/ubuntu.sources && rm -f /etc/apt/sources.list

RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates curl git build-essential gawk make \
        meson ninja-build \
        libcurl4-openssl-dev libexpat1-dev gettext libssl-dev zlib1g-dev libpcre2-dev \
        pkg-config \
        jq ripgrep \
        postgresql-16 \
    && rm -rf /var/lib/apt/lists/*

# The Go toolchain the Makefile drives (GOTOOLCHAIN=local; go.mod names 1.26.0).
# Staged by build.sh from the host — the version the repository develops with.
COPY go-dir /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH

# The mirror the network in this deployment reaches; the default proxy is
# unreachable. Module downloads in the image honor it.
ENV GOPATH=/usr/local/go-mod GOMODCACHE=/usr/local/go-mod GOPROXY=https://goproxy.cn,direct GOCACHE=/ci/gocache

# A world-writable build cache and a world-readable module cache: the lanes
# re-execute the test commands as the non-root ubuntu user (deploy/ci-lane.sh)
# because the tests fail writes via permission bits (a read-only directory),
# which a root process never obeys. The image itself stays root — the deep
# lane starts postgres as root.
RUN mkdir -p /usr/local/go-mod /ci/gocache && chmod 777 /ci/gocache

# The graft CLI built from the ref the image was built from, statically
# linked so a container can carry it without a runtime toolchain.
COPY graft /usr/local/bin/graft
RUN chmod 0755 /usr/local/bin/graft

# The quality-gate tools, baked in: the gate step of the pipeline runs the
# same binaries the repository's Makefile targets invoke.
COPY ole-utils-ci /usr/local/bin/ole-utils-ci
COPY gomut /usr/local/bin/gomut
RUN chmod 0755 /usr/local/bin/ole-utils-ci /usr/local/bin/gomut

# Warm the Go module cache for the repository. Only the dependency files are
# copied here, so this layer is invalidated when they change, not on every
# commit.
COPY bake /opt/git-ai-ci/build
RUN chmod -R a+r /opt/git-ai-ci/build

COPY go.mod go.sum /src/
COPY tools/graft-agents/go.mod tools/graft-agents/go.sum /src/tools/graft-agents/
COPY tools/gotestsum/go.mod tools/gotestsum/go.sum /src/tools/gotestsum/
WORKDIR /src
RUN go mod download \
    && go -C tools/graft-agents mod download \
    && go -C tools/gotestsum mod download \
    && chmod -R a+rwX /usr/local/go-mod

ENV GRAFT_CI_GO_VERSION=1.26.0
