BINARY  := plugin
VERSION ?= $(shell jq -r .version manifest.json)
LDFLAGS := -s -w -X main.version=$(VERSION)
GOOS    ?= linux
GOARCH  ?= amd64
ZIP     := dist/silo-plugin-ai-$(GOOS)-$(GOARCH).zip

.PHONY: deps test build package clean

deps:
	go mod tidy

test: deps
	go vet ./...
	go test -race ./...

build: deps
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) .

# Install archive for Silo's "Upload Plugin": manifest.json + plugin at the root,
# with the real version and binary checksum written into the manifest.
package: build
	mkdir -p dist/stage
	jq --arg v "$(VERSION)" --arg c "$$(sha256sum $(BINARY) | cut -d' ' -f1)" \
	  '.version = $$v | .checksum = $$c' manifest.json > dist/stage/manifest.json
	cp $(BINARY) dist/stage/plugin
	rm -f $(ZIP) && cd dist/stage && zip -q ../$(notdir $(ZIP)) manifest.json plugin
	rm -rf dist/stage
	@echo "Built $(ZIP)"

clean:
	rm -rf $(BINARY) dist
