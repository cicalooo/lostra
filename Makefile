VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X lostra/internal/agent.Version=$(VERSION)
PREFIX  ?= $(HOME)/.local
BIN     := bin/lostra

.PHONY: build install uninstall test test-basalt vet fuzz clean

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/lostra

install: build
	install -Dm755 $(BIN) $(DESTDIR)$(PREFIX)/bin/lostra

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/lostra

vet:
	go vet ./...

test: vet
	go test -race ./...

# real Basalt server in mock-engine mode (no GPU): BASALT_ROOT=/path/to/basalt make test-basalt
test-basalt:
	go test -race -tags basalt -count=1 ./internal/engine/

fuzz:
	go test -run '^$$' -fuzz FuzzSSEReader -fuzztime 30s ./internal/basalt/
	go test -run '^$$' -fuzz 'FuzzApply$$' -fuzztime 30s ./internal/hashline/
	go test -run '^$$' -fuzz FuzzApplyMoved -fuzztime 30s ./internal/hashline/

clean:
	rm -rf bin dist
