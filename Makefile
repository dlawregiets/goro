BINARY := build/goro

.PHONY: build install test race vet run clean changelog release

build:
	go build -o $(BINARY) ./cmd/goro

test:
	go test ./...

race:
	go test ./... -race

vet:
	go vet ./...

install:
	go install ./cmd/goro

# Requires GORO_MASTER_KEY in the environment.
run:
	GORO_HTTP_LOOPBACK=1 go run ./cmd/goro

clean:
	rm -rf build

# Backfill CHANGELOG.md sections for tags that have none.
changelog:
	./scripts/release.sh changelog

# Cut the release commit. Pass ARGS=--dry-run to preview it.
release:
	./scripts/release.sh release $(ARGS)
