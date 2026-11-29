# A pipeline image that carries the graft CLI.
#
# The build context is this directory plus a statically linked `graft` binary
# built from the same commit the server runs (see build.sh):
#
#   ./build.sh v0.7.0-48-g6201788
#   docker build -t graft-ci:v0.7.0-48-g6201788 .
#
# `git` and `openssh-client` are here so a step can also touch the normal Git
# world (the mirror, a checkout of the forge); the graft CLI itself needs
# neither.
FROM alpine:3

RUN apk add --no-cache ca-certificates git openssh-client

COPY graft /usr/local/bin/graft
RUN chmod 0755 /usr/local/bin/graft

# The runner mounts the token read-only (WOODPECKER_BACKEND_DOCKER_VOLUMES);
# a step sources it with:  export GRAFT_TOKEN="$(cat "$GRAFT_TOKEN_FILE")"
ENV GRAFT_TOKEN_FILE=/run/graft/token
