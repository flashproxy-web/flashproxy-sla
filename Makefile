.PHONY: build origin worker website website-dev deb-dev verify keygen vet test test-race up demo clean

build: origin worker website verify keygen

origin:
	CGO_ENABLED=0 go build -trimpath -o bin/origin ./cmd/origin

worker:
	CGO_ENABLED=0 go build -trimpath -o bin/worker ./cmd/worker

website:
	CGO_ENABLED=0 go build -trimpath -o bin/website ./cmd/website

# TEST build: all-probes availability rule + red [DEV] header (internal/slo devbuild_on.go)
website-dev:
	CGO_ENABLED=0 go build -trimpath -tags dev -o bin/website-dev ./cmd/website

# flashproxy-sla-dev .deb: website-dev + web-dev/ beside the published package
deb-dev:
	deploy/build-deb-dev.sh

verify:
	CGO_ENABLED=0 go build -trimpath -o bin/verify ./cmd/verify

keygen:
	CGO_ENABLED=0 go build -trimpath -o bin/keygen ./cmd/keygen

vet:
	go vet ./...

test:
	go test ./...

# The worker's flusher is concurrent: CI runs this one.
test-race:
	go test -race ./...

up:
	docker compose up --build

demo:
	docker compose --profile demo up --build

clean:
	rm -rf bin out
