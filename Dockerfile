# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM node:22-alpine AS web-builder
WORKDIR /src

COPY docs/frontend-standard ./docs/frontend-standard
COPY web/package.json web/package-lock.json ./web/
RUN cd web && npm ci

COPY web ./web
RUN cd web && npm run typecheck && npm run build

FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS go-builder
WORKDIR /src

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=0.1.0-dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
COPY web/embed.go ./web/embed.go
COPY --from=web-builder /src/web/dist ./web/dist

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags="-s -w -X github.com/CosmoGao/115deck/internal/buildinfo.Version=${VERSION} -X github.com/CosmoGao/115deck/internal/buildinfo.Commit=${COMMIT} -X github.com/CosmoGao/115deck/internal/buildinfo.BuildDate=${BUILD_DATE}" \
    -o /out/115deck ./cmd/115deck

FROM alpine:3.21 AS runtime

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 10001 -S deck \
    && adduser -u 10001 -S -G deck -H -s /sbin/nologin deck \
    && mkdir -p /data \
    && chown 10001:10001 /data

COPY --from=go-builder /out/115deck /usr/local/bin/115deck

ENV DECK_DATA_DIR=/data \
    DECK_LISTEN_ADDR=:8115 \
    DECK_ALLOW_INSECURE_HTTP=false

WORKDIR /data
USER 10001:10001

EXPOSE 8115
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/115deck", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/115deck"]
