# syntax=docker/dockerfile:1
# Glas: one static binary (no cgo) on a distroless base, with no shell and
# no package manager, running as a non-root user. A multi-stage BuildX build.
# The base images are pinned by digest; the build stage downloads nothing
# beyond the Go modules that go.sum pins.

ARG GO_IMAGE=golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

FROM ${GO_IMAGE} AS build
WORKDIR /src
# Build offline with the image's own toolchain: no toolchain download.
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN go build -ldflags "-s -w \
      -X github.com/bjaksic84/glas/internal/version.Version=${VERSION} \
      -X github.com/bjaksic84/glas/internal/version.Commit=${COMMIT} \
      -X github.com/bjaksic84/glas/internal/version.BuildDate=${BUILD_DATE}" \
      -o /out/glas ./cmd/glas

FROM ${RUNTIME_IMAGE}
COPY --from=build /out/glas /glas
USER 65532:65532
# 8080 serves the app; 8081 (/livez, /readyz, /metrics) stays internal.
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=2s --start-period=5s --retries=3 CMD ["/glas", "healthcheck"]
ENTRYPOINT ["/glas"]
CMD ["serve"]
