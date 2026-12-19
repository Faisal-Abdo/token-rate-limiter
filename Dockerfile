# Build stage: static binary, no cgo.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ratelimiter ./cmd/ratelimiter

# Run stage: small image, non-root user. wget is part of busybox, used by the healthcheck.
FROM alpine:3.21
RUN adduser -D -u 10001 ratelimiter
USER ratelimiter
COPY --from=build /out/ratelimiter /usr/local/bin/ratelimiter
EXPOSE 8080 8081
HEALTHCHECK --interval=5s --timeout=2s --start-period=3s --retries=3 \
  CMD wget -q -O /dev/null http://127.0.0.1:8081/healthz || exit 1
ENTRYPOINT ["ratelimiter"]
