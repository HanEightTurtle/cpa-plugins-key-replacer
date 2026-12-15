PLUGIN_ID := keyword-replacer
OUT_DIR ?= bin
TEST_FLAGS ?= -race
GOOS := $(shell go env GOOS)
GOARCH := $(shell go env GOARCH)

ifeq ($(GOOS),windows)
EXT := dll
else ifeq ($(GOOS),darwin)
EXT := dylib
else
EXT := so
endif

TARGET := $(OUT_DIR)/$(PLUGIN_ID).$(EXT)

.PHONY: build test test-web test-all test-abi package install clean

build:
	mkdir -p $(OUT_DIR)
	CGO_ENABLED=1 go build -trimpath -buildmode=c-shared -o $(TARGET) .

test:
	go test $(TEST_FLAGS) ./...

# The management page is embedded from web/index.html; its tests run under node.
test-web:
	@if command -v node >/dev/null 2>&1; then \
		node web/index.test.cjs; \
	else \
		echo "node is not installed; skipping the management UI tests" >&2; \
	fi

test-all: test test-web

test-abi:
	CGO_ENABLED=1 go test -count=1 -run '^TestNativeABI$$' -v .

package: build
	go run ./cmd/package -bin "$(OUT_DIR)" -out "$(OUT_DIR)/dist"
	cd "$(OUT_DIR)/dist" && cat *.zip.sha256 > checksums.txt

install: build
	@set -eu; \
	test -n "$(PLUGIN_DIR)" || { echo "PLUGIN_DIR is required" >&2; exit 1; }; \
	dir="$(PLUGIN_DIR)/$(GOOS)/$(GOARCH)"; \
	dest="$$dir/$(PLUGIN_ID).$(EXT)"; \
	mkdir -p "$$dir"; \
	test ! -d "$$dest"; \
	tmp=$$(mktemp "$$dir/.$(PLUGIN_ID).XXXXXX"); \
	trap 'rm -f "$$tmp"' EXIT; \
	digest() { \
		if command -v sha256sum >/dev/null 2>&1; then sha256sum "$$1"; \
		else shasum -a 256 "$$1"; fi; \
	}; \
	source_hash=$$(digest "$(TARGET)"); \
	install -m 755 "$(TARGET)" "$$tmp"; \
	tmp_hash=$$(digest "$$tmp"); \
	test "$${source_hash%% *}" = "$${tmp_hash%% *}"; \
	mv -f "$$tmp" "$$dest"; \
	dest_hash=$$(digest "$$dest"); \
	test "$${source_hash%% *}" = "$${dest_hash%% *}"

clean:
	rm -f $(TARGET) $(OUT_DIR)/$(PLUGIN_ID).h
