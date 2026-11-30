BINARY := build/goro

.PHONY: build install test race vet run clean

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
