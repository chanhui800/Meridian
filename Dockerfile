# Build stage
FROM --platform=$BUILDPLATFORM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -tags agent -trimpath -buildvcs=false -ldflags="-s -w -X main.appVersion=${VERSION} -X main.buildMode=agent" -o meridian-agent-linux-amd64 ./cmd/meridian && \
    CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -tags agent -trimpath -buildvcs=false -ldflags="-s -w -X main.appVersion=${VERSION} -X main.buildMode=agent" -o meridian-agent-linux-arm64 ./cmd/meridian

# Cross-compile on the native builder; never compile Go under QEMU. These
# arguments are declared after the shared Agent build so both image platforms
# can reuse that layer.
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -buildvcs=false -ldflags="-s -w -X main.appVersion=${VERSION} -X main.buildMode=controller" -o meridian ./cmd/meridian

# Runtime stage
FROM alpine:3.24@sha256:28bd5fe8b56d1bd048e5babf5b10710ebe0bae67db86916198a6eec434943f8b

RUN apk add --no-cache ca-certificates libcap su-exec tzdata

WORKDIR /app
RUN addgroup -S meridian && \
    adduser -S -D -H -u 10001 -G meridian meridian && \
    mkdir -p /app/data && \
    chown meridian:meridian /app/data && \
    chmod 0700 /app/data
COPY --from=builder --chown=root:root --chmod=0555 /app/meridian /app/meridian
COPY --from=builder --chown=root:root --chmod=0555 /app/meridian-agent-linux-amd64 /app/meridian-agent-linux-amd64
COPY --from=builder --chown=root:root --chmod=0555 /app/meridian-agent-linux-arm64 /app/meridian-agent-linux-arm64
COPY --chown=root:root --chmod=0555 scripts/docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN setcap cap_net_bind_service=+ep /app/meridian && \
    getcap /app/meridian | grep -Fq 'cap_net_bind_service=ep'

EXPOSE 9090

ENV PORT=9090
ENV DB_PATH=/app/data/meridian.db

VOLUME ["/app/data"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/app/meridian", "--healthcheck"]

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["./meridian"]
