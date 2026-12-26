# Recipes use Go commands so they run on all six native targets.
core_ref := env("CORE_COVERGATE_REF", "v0.1.2")

build:
    go build ./...

test:
    go test ./... -count=1 -timeout=15m

format:
    gofmt -w .

lint:
    go vet ./...
    go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run

coverage:
    go run "github.com/outelier/core/cmd/covergate@{{core_ref}}" collect --out coverage

check: lint coverage

audit:
    go mod verify
    go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

release-check: check audit
