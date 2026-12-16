.PHONY: build origin worker website website-dev debs deb deb-dev verify keygen version vet test test-race up demo clean

# The version every binary carries (internal/version): the git tag on a tagged
# commit, `git describe` otherwise. Override: make build VERSION=1.2.3
VERSION ?= $(shell deploy/version.sh)
LDFLAGS := -X github.com/flashproxy/flashproxy-status/internal/version.version=$(VERSION)
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"

build: origin worker website verify keygen

origin:
	$(GOBUILD) -o bin/origin ./cmd/origin

worker:
	$(GOBUILD) -o bin/worker ./cmd/worker

website:
	$(GOBUILD) -o bin/website ./cmd/website

# TEST build: all-probes availability rule + red [DEV] header (internal/slo devbuild_on.go)
website-dev:
	$(GOBUILD) -tags dev -o bin/website-dev ./cmd/website

version:
	@echo $(VERSION)

# .deb packages into out/ (deploy/build-deb.sh); a tag push builds both in CI (release.yml)
debs:
	deploy/build-deb.sh -v $(VERSION)

deb:
	deploy/build-deb.sh -p sla -v $(VERSION)

# flashproxy-sla-dev: website-dev + web-dev/ beside the published package
deb-dev:
	deploy/build-deb.sh -p sla-dev -v $(VERSION)

verify:
	$(GOBUILD) -o bin/verify ./cmd/verify

keygen:
	$(GOBUILD) -o bin/keygen ./cmd/keygen

vet:
	go vet ./...

test:
	go test ./...

# The worker's flusher is concurrent: CI runs this one.
test-race:
	go test -race ./...

up:
	VERSION=$(VERSION) docker compose up --build

demo:
	VERSION=$(VERSION) docker compose --profile demo up --build

clean:
	rm -rf bin out
