# Build the static binary, then ship it on a small image that can run it.
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/goro ./cmd/goro

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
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
