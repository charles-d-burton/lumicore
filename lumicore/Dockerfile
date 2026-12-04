ARG BUILD_FROM=alpine:3.20

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG TARGETVARIANT=""
ARG VERSION=dev

WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal

RUN GOARM="" && \
    if [ "$TARGETARCH" = "arm" ] && [ "$TARGETVARIANT" = "v7" ]; then GOARM=7; fi && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=$GOARM \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/lumicore ./cmd/lumicore

FROM ${BUILD_FROM}
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /out/lumicore /usr/local/bin/lumicore

EXPOSE 8765
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/lumicore"]
CMD ["serve", "--listen", ":8765", "--state-dir", "/data/lumicore"]
