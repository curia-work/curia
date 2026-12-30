GO ?= $(shell command -v go || echo /usr/local/bin/go)
DIST_DIR ?= dist-go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/curia-work/curia/internal/cli.Version=$(VERSION)

.PHONY: build build-ui install test test-e2e bench check-zero-python clean \
        build-go build-go-ui test-go build-go-all clean-go

build: build-go

build-ui: build-go-ui

install:
	./install.sh

build-go:
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/curia ./cmd/curia
	@ln -sf curia $(DIST_DIR)/curia-agy-statusline

build-go-ui:
	@mkdir -p $(DIST_DIR)
	@if [ ! -f desktop/dist/index.html ]; then (cd desktop && npm run build:renderer); fi
	@set -e; \
	BACKUP=$$(mktemp -d); \
	cp -R internal/workbench/ui_dist "$$BACKUP/ui_dist"; \
	cleanup() { rm -rf internal/workbench/ui_dist && mv "$$BACKUP/ui_dist" internal/workbench/ui_dist && rmdir "$$BACKUP"; }; \
	trap cleanup EXIT; \
	rm -rf internal/workbench/ui_dist && mkdir -p internal/workbench/ui_dist; \
	cp -R desktop/dist/. internal/workbench/ui_dist/; \
	find internal/workbench/ui_dist -name '*.map' -delete; \
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/curia ./cmd/curia; \
	ln -sf curia $(DIST_DIR)/curia-agy-statusline

check-zero-python:
	@set -e; \
	PY_FILES=$$(find . \( -path ./.git -o -path ./desktop/node_modules -o -path ./desktop/dist -o -path ./desktop/src-tauri/target -o -path ./dist-go -o -path ./build \) -prune -o \( -name '*.py' -o -name 'pyproject.toml' -o -name 'requirements*.txt' -o -name 'setup.py' -o -name 'setup.cfg' -o -name 'Pipfile' -o -name 'poetry.lock' \) -print); \
	if [ -n "$$PY_FILES" ]; then \
		echo "ERROR: zero-Python static gate failed; found forbidden files:" >&2; \
		echo "$$PY_FILES" >&2; \
		exit 1; \
	fi; \
	PY_SHEBANGS=$$(find . \( -path ./.git -o -path ./desktop/node_modules -o -path ./desktop/dist -o -path ./desktop/src-tauri/target -o -path ./dist-go -o -path ./build \) -prune -o -type f -exec sh -c 'for f; do IFS= read -r line < "$$f" 2>/dev/null || continue; case "$$line" in "#!"*python*) printf "%s: %s\n" "$$f" "$$line" ;; esac; done' _ {} +); \
	if [ -n "$$PY_SHEBANGS" ]; then \
		echo "ERROR: zero-Python static gate failed; found Python shebang scripts:" >&2; \
		echo "$$PY_SHEBANGS" >&2; \
		exit 1; \
	fi; \
	echo "OK: zero-Python static gate passed (0 .py files, 0 Python manifests, 0 Python shebangs)"

test: check-zero-python test-go

test-go:
	$(GO) test -race ./internal/... ./cmd/... ./prompts/...

test-e2e: check-zero-python
	$(GO) test -v -count=1 ./e2e/...

bench: build-go
	CGO_ENABLED=0 $(GO) build -trimpath -o $(DIST_DIR)/curia-bench ./cmd/curia-bench
	$(DIST_DIR)/curia-bench --curia-bin $(DIST_DIR)/curia

build-go-all:
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/curia-linux-amd64 ./cmd/curia
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/curia-linux-arm64 ./cmd/curia
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/curia-darwin-arm64 ./cmd/curia

clean: clean-go

clean-go:
	rm -rf $(DIST_DIR)
