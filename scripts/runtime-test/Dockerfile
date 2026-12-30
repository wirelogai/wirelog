# Test tools only. Nothing here is part of the WireLog image.
#
# MinIO no longer publishes images or binaries, so it is built from the Go
# module proxy at a pinned commit that the Go checksum database verifies.
FROM clickhouse/clickhouse-server:26.12.8.12@sha256:a5b738bf011047fd0ffa6f3bc404741babb3a54329dd9e908ea87e4b8034c773 AS clickhouse

FROM golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS minio-build
RUN CGO_ENABLED=0 go install -trimpath -ldflags='-s -w' github.com/minio/minio@v0.0.0-20260212201848-7aac2a2c5b7c

FROM golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS s3ctl-build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY scripts/runtime-test/s3ctl ./scripts/runtime-test/s3ctl
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /s3ctl ./scripts/runtime-test/s3ctl

# The bucket for the end-to-end script.
FROM busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028 AS store
COPY --from=minio-build /go/bin/minio /usr/bin/minio
COPY --from=s3ctl-build /s3ctl /usr/bin/s3ctl

# Runs the Go tests, which start their own ClickHouse and MinIO processes.
FROM golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS gotest
COPY --from=clickhouse /usr/bin/clickhouse /usr/bin/clickhouse
COPY --from=minio-build /go/bin/minio /usr/bin/minio
# The mounted checkout belongs to another user, so git refuses to describe it.
ENV GOFLAGS=-buildvcs=false
WORKDIR /src

