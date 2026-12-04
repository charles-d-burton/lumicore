BINARY := lumicore
PKG := ./cmd/lumicore
DIST := dist
VERSION ?= $(shell sed -nE 's/^version:[[:space:]]*"?([^"#[:space:]]+)"?.*/\1/p' lumicore/config.yaml | head -n1)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build test vet dist clean check-version bump release

all: test build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/$(BINARY) $(PKG)

test:
	go test -race -v ./...

vet:
	go vet ./...

check-version:
	bash scripts/check-version.sh

bump:
	@if ! printf '%s' "$(VERSION)" | grep -qE '^[0-9]+\.[0-9]+\.[0-9]+$$'; then \
		echo "Usage: make bump VERSION=X.Y.Z" >&2; exit 1; \
	fi
	@sed -i -E 's/^version:[[:space:]]*"?[^"#[:space:]]+"?/version: "$(VERSION)"/' lumicore/config.yaml
	@python3 -c 'import json, sys; p = "custom_components/lumicore/manifest.json"; d = json.load(open(p)); d["version"] = sys.argv[1]; open(p, "w").write(json.dumps(d, indent=2) + "\n")' "$(VERSION)"
	@bash scripts/check-version.sh "v$(VERSION)" >/dev/null
	@echo "Updated lumicore/config.yaml and custom_components/lumicore/manifest.json to $(VERSION)"

release:
	@if ! printf '%s' "$(VERSION)" | grep -qE '^[0-9]+\.[0-9]+\.[0-9]+$$'; then \
		echo "Usage: make release VERSION=X.Y.Z" >&2; exit 1; \
	fi
	@if [ "$$(git branch --show-current)" != "main" ]; then \
		echo "ERROR: Releases must be cut from main (currently on $$(git branch --show-current))." >&2; exit 1; \
	fi
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "ERROR: Working tree is not clean. Commit or stash changes first." >&2; exit 1; \
	fi
	@if git rev-parse -q --verify "refs/tags/v$(VERSION)" >/dev/null; then \
		echo "ERROR: Tag v$(VERSION) already exists." >&2; exit 1; \
	fi
	@$(MAKE) bump VERSION="$(VERSION)"
	git add lumicore/config.yaml custom_components/lumicore/manifest.json
	git commit -m "chore: release v$(VERSION)"
	git tag "v$(VERSION)"
	git push origin main "v$(VERSION)"

dist: clean
	mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux   GOARCH=amd64          go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/$(BINARY)-linux-amd64        $(PKG)
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm64          go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/$(BINARY)-linux-arm64        $(PKG)
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm   GOARM=7  go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/$(BINARY)-linux-armv7        $(PKG)
	CGO_ENABLED=0 GOOS=darwin  GOARCH=amd64          go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/$(BINARY)-darwin-amd64       $(PKG)
	CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64          go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/$(BINARY)-darwin-arm64       $(PKG)
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64          go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/$(BINARY)-windows-amd64.exe  $(PKG)

clean:
	rm -rf bin $(DIST)
