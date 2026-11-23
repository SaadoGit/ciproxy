# Fast lane: `make check`. Full lane (once per milestone): `make gate`.
SHELL := /bin/sh

.PHONY: check gate build

check:
	gofmt -l . | (! grep .)
	for os in linux darwin windows; do CGO_ENABLED=0 GOOS=$$os go vet ./... || exit 1; done
	go test ./... -count=1
	for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64; do \
		export GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0; \
		go build -trimpath -o /dev/null ./cmd/ciproxy && go test -c -o /dev/null ./internal/store || exit 1; \
	done
	scripts/check-hygiene.sh && go run ./cmd/ciproxy version

gate: check
	go test -tags e2e ./test/e2e $(addprefix ./,$(wildcard test/security)) -count=1

build:
	CGO_ENABLED=0 go build -trimpath -o bin/ciproxy ./cmd/ciproxy
