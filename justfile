default:
    @just --list

proto:
    cd proto && buf format -w && buf lint && buf generate

test:
    go test -race ./...
    cd sdks/go && go test -race ./...
    cd sdks/rust && cargo test
    cd workers/geoip-edge && pnpm run test

build:
    go build -o bin/geoipd ./cmd/geoipd
    go build -o bin/geoip-publisher ./cmd/geoip-publisher

check:
    go vet ./...
    go test -race ./...
    go build ./...
    cd sdks/go && go vet ./... && go test -race ./...
    cd sdks/rust && cargo clippy --all-targets -- -D warnings && cargo test
    cd workers/geoip-edge && pnpm run check
