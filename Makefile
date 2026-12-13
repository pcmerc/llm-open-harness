.PHONY: build test lint sandbox-image
build:
	go build -trimpath -o bin/ ./cmd/...
test:
	go test -race ./...
lint:
	go vet ./... && test -z "$$(gofmt -l .)"
sandbox-image:
	docker build -t harness-sandbox:latest sandbox
