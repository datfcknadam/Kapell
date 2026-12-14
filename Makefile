.PHONY: build test vet

build:
	go build -o bin/orchestrator ./cmd/orchestrator

test:
	go test ./...

vet:
	go vet ./...

.PHONY: kapell
kapell:
	go build -o bin/kapell ./cmd/orchestrator
