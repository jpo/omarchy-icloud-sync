.PHONY: build install test vet tidy clean

BINARY := icloud-sync
INSTALL_DIR ?= $(HOME)/.local/bin

build:
	go build -trimpath -ldflags="-s -w" -o bin/$(BINARY) ./cmd/icloud-sync

install: build
	install -Dm755 bin/$(BINARY) $(INSTALL_DIR)/$(BINARY)

test:
	go test -race ./...

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -rf bin
