.PHONY: build install install-plugin test test-plugin vet tidy clean

BINARY := icloud-sync
INSTALL_DIR ?= $(HOME)/.local/bin
PLUGIN_ID := jpo.icloud-sync
PLUGIN_DIR ?= $(HOME)/.config/omarchy/plugins/$(PLUGIN_ID)

build:
	go build -trimpath -ldflags="-s -w" -o bin/$(BINARY) ./cmd/icloud-sync

install: build
	install -Dm755 bin/$(BINARY) $(INSTALL_DIR)/$(BINARY)

install-plugin:
	mkdir -p $(PLUGIN_DIR)/i18n
	install -Dm644 packaging/omarchy-plugin/manifest.json $(PLUGIN_DIR)/manifest.json
	install -Dm644 packaging/omarchy-plugin/Panel.qml $(PLUGIN_DIR)/Panel.qml
	install -Dm644 packaging/omarchy-plugin/Service.qml $(PLUGIN_DIR)/Service.qml
	install -Dm644 packaging/omarchy-plugin/Model.js $(PLUGIN_DIR)/Model.js
	install -Dm644 packaging/omarchy-plugin/i18n/en.json $(PLUGIN_DIR)/i18n/en.json

test:
	go test -race ./...

test-plugin:
	node --test packaging/omarchy-plugin/Model.test.mjs

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -rf bin
