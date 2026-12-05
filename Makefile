GO  ?= go
BIN ?= bin
IMAGE_TAG  ?= dev
IMAGE_REPO ?= ghcr.io/huponx
# database of `make db` at the repo root; the store tests need it migrated (V53 and V54)
TEST_DB ?= postgres://postgres:postgres@localhost:5432/finance?sslmode=disable

.PHONY: help tidy upgrade outdated test vet build run docker clean

help:
	@printf '%s\n' \
		'tidy    go mod tidy' \
		'upgrade  upgrade the dependencies (PATCH=1: patch releases only), tidy, build and test' \
		'outdated  list the dependencies that have a newer version' \
		'test    go test -race ./... (the database tests are skipped without FINANCE_TEST_POSTGRES_URL)' \
		'vet     go vet ./...' \
		'build   finance into $(BIN)/' \
		'run     go run ./cmd/finance (reads the environment, see .env.example)' \
		'docker  build the image'

tidy:
	GOWORK=off $(GO) mod tidy

PATCH ?=
upgrade:
	GOWORK=off $(GO) get -u$(if $(PATCH),=patch) ./...
	GOWORK=off $(GO) mod tidy
	GOWORK=off $(GO) build ./...
	GOWORK=off $(GO) test ./...

outdated:
	@GOWORK=off $(GO) list -u -m -f '{{if and .Update (not .Indirect)}}{{.Path}} {{.Version}} -> {{.Update.Version}}{{end}}' all

# The database tests create their own users and delete what they made; a throwaway database is better than the dev one.
test:
	FINANCE_TEST_POSTGRES_URL='$(TEST_DB)' $(GO) test -race -count=1 ./...

vet:
	$(GO) vet ./...

build:
	@mkdir -p $(BIN)
	$(GO) build -o $(BIN)/finance ./cmd/finance

run:
	$(GO) run ./cmd/finance

docker:
	docker build -f build/finance/Dockerfile -t $(IMAGE_REPO)/finance:$(IMAGE_TAG) .

clean:
	rm -rf $(BIN)
