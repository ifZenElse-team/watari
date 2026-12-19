# watari: an image of a single static binary.
# The build input is pinned by digest (the digest of the multi-platform index),
# so a moved tag cannot change what is built; the line is updated by Dependabot
# (tag and digest together). No "# syntax=" line: the Dockerfile frontend built
# into BuildKit handles everything used here (RUN --mount, FROM --platform), and
# an external frontend would be one more image pulled from Docker Hub. CI pulls
# the golang image through mirror.gcr.io (the buildkitd config of
# .github/workflows/ci.yml and release.yml); the digest is the same there.
# Locally:
#   docker build -f deploy/Dockerfile -t watari:dev .
# Several architectures at once (the compiler runs on the build machine and
# cross-compiles, no emulation is needed):
#   docker buildx build --platform linux/amd64,linux/arm64 -f deploy/Dockerfile .
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
WORKDIR /src
RUN apk add --no-cache ca-certificates git
ENV CGO_ENABLED=0
# Manifests first: the modules layer stays cached while go.sum does not change.
# Every module is public: the agent client (bannin/client) is part of this module.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# The version the binary reports (logs, -version, /status, build info metric):
# RELEASE when it is set (CI passes the tag of a tag pipeline, empty otherwise),
# else VERSION (the commit in CI, "dev" locally).
ARG VERSION=dev
ARG RELEASE=
# The platform of the image (set by BuildKit, --platform); the build stage
# itself runs on the platform of the build machine.
ARG TARGETOS
ARG TARGETARCH
# The module path is read from go.mod, not written here.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -trimpath -ldflags="-s -w -X $(go list -m)/internal/app.Version=${RELEASE:-${VERSION}}" \
      -o /out/watari ./cmd/watari

# Empty base: no shell, no packages. Root certificates are for TLS tunnel
# probes (tls://, https://). No network privileges are needed: the tunnels and
# the network stack live inside the process.
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/watari /watari
# Licenses of the third-party modules in the binary (hack/third-party-licenses.sh)
# and the project's own license next to them.
COPY --from=build /src/THIRD_PARTY_LICENSES /licenses
COPY --from=build /src/LICENSE /licenses/LICENSE
USER 65534:65534
EXPOSE 8888 1080 9090
ENTRYPOINT ["/watari"]
CMD ["-config", "/etc/watari/config.yaml"]
