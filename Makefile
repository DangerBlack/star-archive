BINARY := star-archive
PKG    := ./cmd/star-archive

.PHONY: all build test test-shell lint fmt docker clean

all: lint test build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(BINARY) $(PKG)

# The behavioral spec. Runs against the Go binary by default.
test:
	./test/run-tests.sh

# The same spec, run against the retired bash implementation.
test-shell:
	IMPL=shell ./test/run-tests.sh

lint:
	gofmt -l ./cmd ./test/stubsrv
	go vet ./...

fmt:
	gofmt -w ./cmd ./test/stubsrv

docker:
	docker build -t star-archive:latest .

clean:
	rm -f $(BINARY)
	go clean
