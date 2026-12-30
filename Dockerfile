# WireLog as one container: the server supervises its own ClickHouse.
#
# Everything lives in /data. See compose.example.yml for the settings.

# Pinned by digest, so that a rebuild cannot change the database version.
FROM clickhouse/clickhouse-server:26.8.74.6@sha256:c6b206e985659854706fa3b3f2d2c65811f0992401e759b409c569f2ac01715a AS clickhouse

FROM --platform=$BUILDPLATFORM golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY public ./public
ARG TARGETOS TARGETARCH
ARG VERSION=dev
# GOTAGS=runtimetest adds the failpoints and short intervals that tests use.
ARG GOTAGS=""
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -tags "$GOTAGS" -ldflags "-s -w -X main.version=$VERSION" -o /out/wirelog ./cmd/wirelog \
    && mkdir -p /out/data

# ClickHouse carries the licences of everything it was built from. Many are the same text.
FROM --platform=$BUILDPLATFORM clickhouse/clickhouse-server:26.8.74.6@sha256:c6b206e985659854706fa3b3f2d2c65811f0992401e759b409c569f2ac01715a AS clickhouse-notices
RUN clickhouse local --query "SELECT arrayStringConcat(arraySort(groupUniqArray(library_name || ' (' || license_type || ')')), ', ') \
    || '\n\n' || license_text || '\n\n' || repeat('=', 80) || '\n' FROM system.licenses GROUP BY license_text ORDER BY min(library_name) \
    FORMAT TSVRaw" > /CLICKHOUSE_NOTICES.txt && grep -q 'Apache License' /CLICKHOUSE_NOTICES.txt

# Not based on the ClickHouse image itself: that one declares its own anonymous
# volume and open ports, which a child image cannot take back. The binary needs
# only glibc. This base has that, CA certificates, and no shell.
FROM gcr.io/distroless/base-nossl-debian12:nonroot@sha256:be40c00dfabd86576d92666e87e406714d5618342de1a0c213ad232de255172e
COPY --from=clickhouse /usr/bin/clickhouse /usr/bin/clickhouse
COPY --from=build /out/wirelog /usr/bin/wirelog
COPY LICENSE THIRD_PARTY_NOTICES.txt /usr/share/doc/wirelog/
COPY --from=clickhouse-notices /CLICKHOUSE_NOTICES.txt /usr/share/doc/wirelog/
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
# Not /data: settings are also read from a .env file in the working directory.
WORKDIR /
VOLUME /data
# 3000 serves everything. 3001 takes events only, and may face the internet.
EXPOSE 3000 3001
# A first start on a large bucket restores for a while. Failures in the start
# period do not count, and the first success ends it.
HEALTHCHECK --interval=30s --timeout=5s --start-period=30m --start-interval=2s --retries=3 \
    CMD ["/usr/bin/wirelog", "-healthcheck"]
ENTRYPOINT ["/usr/bin/wirelog"]
