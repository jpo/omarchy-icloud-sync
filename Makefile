.PHONY: build install install-plugin validate-plugin test test-plugin vet tidy clean

BINARY := icloud-sync
INSTALL_DIR ?= $(HOME)/.local/bin
PLUGIN_ID := io.github.jpo.icloud-sync
PLUGIN_DIR ?= $(HOME)/.config/omarchy/plugins/$(PLUGIN_ID)
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//' || echo 0.4.0-dev)
LDFLAGS := -s -w -X github.com/jpo/omarchy-icloud-sync/internal/cli.Version=$(VERSION)

build:
	go build -trimpath -ldflags="$(LDFLAGS)" -o bin/$(BINARY) ./cmd/icloud-sync

install: build
	install -Dm755 bin/$(BINARY) $(INSTALL_DIR)/$(BINARY)

install-plugin:
	mkdir -p $(PLUGIN_DIR)/plugin/i18n
	install -Dm644 manifest.json $(PLUGIN_DIR)/manifest.json
	install -Dm644 plugin/Panel.qml $(PLUGIN_DIR)/plugin/Panel.qml
	install -Dm644 plugin/Service.qml $(PLUGIN_DIR)/plugin/Service.qml
	install -Dm644 plugin/Model.js $(PLUGIN_DIR)/plugin/Model.js
	install -Dm755 plugin/bootstrap.sh $(PLUGIN_DIR)/plugin/bootstrap.sh
	install -Dm644 plugin/i18n/en.json $(PLUGIN_DIR)/plugin/i18n/en.json

validate-plugin:
	omarchy plugin validate .

test:
	go test -race ./...

test-plugin:
	node --test plugin/Model.test.mjs

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -rf bin
