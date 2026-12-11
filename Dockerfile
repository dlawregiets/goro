# Build the static binary, then ship it on a small image that can run it.
FROM golang:1.27-alpine@sha256:cf2fc05a29c7c40e7e14c6528ed5ca016d2b82daa1104c8004d9679589c7ed4d AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/goro ./cmd/goro

FROM alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
# sqlite3 CLI is for the docker-compose backup job (ofelia runs it in here).
RUN apk add --no-cache ca-certificates tzdata sqlite \
 && adduser -D -H -u 10001 -s /sbin/nologin goro \
 && mkdir -p /data \
 && chown goro:goro /data

COPY --from=build /out/goro /usr/local/bin/goro

# The database, the self-signed cert.pem/key.pem, or your own TLS pair.
VOLUME /data
ENV GORO_DB=/data/goro.db

USER 10001
EXPOSE 8443
ENTRYPOINT ["/usr/local/bin/goro"]
