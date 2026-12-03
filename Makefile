BINARY := lumicore
PKG := ./cmd/lumicore
DIST := dist
VERSION ?= 0.1.0
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build test vet dist clean

all: test build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/$(BINARY) $(PKG)

test:
	go test -race -v ./...

vet:
	go vet ./...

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
