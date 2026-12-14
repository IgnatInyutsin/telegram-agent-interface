.PHONY: build test test-race vet clean

BIN := bin/telegram-agent-interface

build:
	go build -trimpath -ldflags "-s -w" -o $(BIN) ./cmd/telegram-agent-interface

test:
	go test ./...

test-race:
	go test -race ./...

vet:
	go vet ./...

clean:
	rm -rf bin
