# Single source of truth for the version. Makefile, nfpm.yaml, and the binary all read it, so
# they cannot drift the way they did when the project shipped v0.8.0 while every machine-readable
# field still said 0.1.0.
VERSION := $(shell cat VERSION)
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

BINARY_DIR := bin
DIST_DIR := dist
MODULE := github.com/deziss/tasch
PKG_ARCHES := amd64 arm64

# -trimpath keeps absolute build paths out of the binary; -s -w strips symbols. Both the
# Makefile and build.sh use these, so `make build` and a release build produce the same artifact
# — previously the packaged binary was the unstripped, untrimmed Makefile output.
LDFLAGS := -s -w \
	-X '$(MODULE)/internal/version.Version=$(VERSION)' \
	-X '$(MODULE)/internal/version.Commit=$(COMMIT)' \
	-X '$(MODULE)/internal/version.BuildDate=$(BUILD_DATE)'
GOFLAGS := -trimpath

.PHONY: all build build-all clean proto test test-race test-windows lint vet fmt fmt-check vulncheck verify run-test package pkg-bin deb rpm checksums version

all: verify build

build:
	@echo "Building tasch $(VERSION) ($(COMMIT))..."
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags="$(LDFLAGS)" -o $(BINARY_DIR)/tasch ./cmd/tasch
	@echo "Done. Binary: $(BINARY_DIR)/tasch"

# Compiles every target from one command, without producing artifacts. On a mixed-OS cluster a change
# to a build-tagged file breaks exactly one GOOS, and `make build` compiles only the host's, so this
# is what catches it before push. Windows users: .\build.ps1 is the equivalent.
build-all:
	@for goos in linux windows darwin; do \
		for goarch in amd64 arm64; do \
			printf '  %s/%s\n' $$goos $$goarch; \
			CGO_ENABLED=0 GOOS=$$goos GOARCH=$$goarch go build $(GOFLAGS) ./... || exit 1; \
		done; \
	done
	@echo "All targets compile."

# Compile-checks the Windows tree, including its tests. The Windows exec and Job Object tests cannot
# run on Linux, but a test file that stopped compiling would otherwise be caught only by CI, after
# the change had already been pushed.
test-windows:
	@echo "Compile-checking windows/amd64 tests..."
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go vet ./...
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go test -run XXX_NONE ./... >/dev/null
	@echo "Windows tree compiles. Run the tests themselves on Windows or in CI."

version:
	@echo $(VERSION)

clean:
	rm -rf $(BINARY_DIR) $(DIST_DIR)

fmt:
	gofmt -w .

fmt-check:
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "These files are not gofmt-formatted:"; echo "$$unformatted"; exit 1; \
	fi

vet:
	go vet ./...

lint:
	golangci-lint run ./...

test:
	go test ./...

test-race:
	go test ./... -race -cover

vulncheck:
	govulncheck ./...

# Everything CI enforces, runnable in one command before pushing.
verify: fmt-check vet test-race

# End-to-end integration suite. Runs real master and worker processes.
run-test:
	./test.sh

proto:
	protoc --proto_path=api/v1 \
		--go_out=api/v1 --go_opt=paths=source_relative \
		--go-grpc_out=api/v1 --go-grpc_opt=paths=source_relative \
		--connect-go_out=api/v1 --connect-go_opt=paths=source_relative \
		api/v1/scheduler.proto

package: deb rpm checksums

# One Linux binary per packaged architecture, whatever the host is.
pkg-bin:
	@for arch in $(PKG_ARCHES); do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build $(GOFLAGS) -ldflags="$(LDFLAGS)" \
			-o $(BINARY_DIR)/linux-$$arch/tasch ./cmd/tasch || exit 1; \
	done

deb rpm: pkg-bin
	@mkdir -p $(DIST_DIR)
	@for arch in $(PKG_ARCHES); do \
		VERSION=$(VERSION) ARCH=$$arch nfpm package --config nfpm.yaml --target $(DIST_DIR)/ --packager $@ || exit 1; \
	done

# Publish these alongside the artifacts. Without them a downloader has no way to tell whether
# the binary they are about to run on every node is the one that was built here.
checksums:
	@cd $(DIST_DIR) && find . -maxdepth 1 -type f ! -name SHA256SUMS -printf '%P\n' | sort | xargs -r sha256sum > SHA256SUMS
	@echo "Wrote $(DIST_DIR)/SHA256SUMS"
