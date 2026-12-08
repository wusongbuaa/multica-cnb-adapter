GORELEASER ?= goreleaser

.PHONY: all fmt lint test build snapshot clean

all: lint test build

fmt:
	gofmt -w .

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "run: make fmt"; exit 1; }
	go mod tidy -diff
	go vet ./...

test:
	go test -race -count=1 ./...

build:
	CGO_ENABLED=0 go build -trimpath -o multica-cnb-adapter ./cmd/multica-cnb-adapter

# Every release artifact (archives, images) without publishing.
snapshot:
	$(GORELEASER) release --snapshot --clean

clean:
	rm -rf dist multica-cnb-adapter
