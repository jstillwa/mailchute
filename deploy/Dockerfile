# syntax=docker/dockerfile:1

# --- Stage 1: build production Go binary (devmode build tag strictly omitted) ---
FROM golang:1.27-alpine AS builder

ARG VERSION=dev
ARG RELEASE_DATE=

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/
COPY web/ web/

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.releaseDate=${RELEASE_DATE}" \
    -o /out/mailchute ./cmd/mailchute

# --- Stage 2: minimal non-root runtime image ---
FROM alpine:3.24

LABEL org.opencontainers.image.source="https://github.com/jstillwa/mailchute"
LABEL org.opencontainers.image.description="Visual branching AI email classifier for Microsoft 365"
LABEL org.opencontainers.image.licenses="Hippocratic-3.0"

RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -g 1000 -S mailchute \
 && adduser -u 1000 -S -G mailchute -H -h /home/mailchute mailchute \
 && mkdir -p /data /secrets \
 && chown 1000:1000 /data

COPY --from=builder /out/mailchute /usr/local/bin/mailchute

USER 1000:1000

EXPOSE 8080
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD wget -q --spider http://127.0.0.1:8080/readyz || exit 1

ENTRYPOINT ["/usr/local/bin/mailchute"]
