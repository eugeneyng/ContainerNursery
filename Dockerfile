# syntax=docker/dockerfile:1

# --- build stage ----------------------------------------------------------
# Build in a full Go image so the final image contains only the binary. The
# stage itself runs on the native build platform; GOOS/GOARCH cross-compile the
# target binary, which keeps multi-arch builds from running the compiler under
# emulation.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build

WORKDIR /src

# Copy the module files before the rest of the source. Docker caches this layer,
# so editing a .go file does not re-download dependencies on the next build.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH

# CGO_ENABLED=0 produces a static binary, which is what lets the runtime image
# stay small and avoids glibc/musl surprises. -trimpath keeps local paths out of
# the binary, and -s -w strips the symbol/DWARF tables.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
    -trimpath \
    -ldflags="-s -w" \
    -o /out/nursery ./cmd/nursery

# --- runtime stage --------------------------------------------------------
FROM alpine:3.22

# Labels make the image self-describing and let GHCR link the package back to
# the repository so it inherits access. The workflow overrides these with
# metadata-action's build-time labels.
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="ContainerNursery" \
      org.opencontainers.image.description="Scale-to-zero reverse proxy for Docker containers" \
      org.opencontainers.image.source="https://github.com/eugeneyng/ContainerNursery" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"

# ca-certificates is here for the day DOCKER_HOST points at a TLS endpoint;
# it costs almost nothing. /data is the mount point for the route YAML. The
# image owns it so a plain `docker run` without a mount still works; compose
# bind-mounts ./data and runs as the host user for writable files.
RUN apk add --no-cache ca-certificates \
 && addgroup -S nursery \
 && adduser -S -G nursery nursery \
 && mkdir -p /data \
 && chown nursery:nursery /data

COPY --from=build /out/nursery /usr/local/bin/nursery

# The config path is relative, so the working directory decides where the
# default config.yaml lives. In the image that is /data.
WORKDIR /data

# Run unprivileged. Docker access is expected to go through a socket proxy (see
# compose.yaml), so this image never needs the socket mounted or a host group
# id. Never chmod 666 the socket instead: that would give every process on the
# host root-equivalent access.
USER nursery

# 8080 is the proxied data path; 8081 is the admin UI. Whether either is
# reachable from outside depends on which ports the container publishes.
EXPOSE 8080 8081

ENTRYPOINT ["/usr/local/bin/nursery"]
