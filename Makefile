BINARY := autora
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test vet tidy install install-user clean

build:
	go build -ldflags "$(LDFLAGS)" -o $(BINARY) .

test:
	go test -race -v ./...

vet:
	go vet ./...

tidy:
	go mod tidy

install: build
	sudo ./deploy/install.sh

install-user: build
	./deploy/install.sh --user

clean:
	rm -f $(BINARY)
