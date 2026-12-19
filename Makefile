# Builds run with -p 2 to keep peak memory low on the dev laptop.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
REGISTRY ?= ghcr.io/ruslanpylypiuk/llm-warmer
LDFLAGS := -s -w -X main.version=$(VERSION)
BINS := controller agent mwctl
IMAGES := controller agent
CONTROLLER_GEN := go run -p 2 sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0
GITLEAKS := go run -p 2 github.com/zricethezav/gitleaks/v8@v8.30.1
GENERATED = api/v1alpha1/zz_generated.deepcopy.go charts/modelwarm/crds/*.yaml

.PHONY: check lint vuln secrets fmt vet test race build linux images push helm-lint generate manifests generated-fresh crdcheck e2e

check: generated-fresh fmt vet test helm-lint

generate:
	$(CONTROLLER_GEN) object paths=./api/...

manifests:
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:artifacts:config=charts/modelwarm/crds

# Regenerates in place and fails if that changed anything, so stale generated files never pass check.
generated-fresh:
	@before="$$(cat $(GENERATED) | shasum)"; \
	$(MAKE) -s generate manifests || exit 1; \
	[ "$$before" = "$$(cat $(GENERATED) | shasum)" ] || { echo "generated files were stale; regenerated them, review and commit"; exit 1; }

# The agent only runs on Linux, so lint what ships. CI pins golangci-lint v2.16.0.
lint:
	GOOS=linux CGO_ENABLED=0 golangci-lint run --concurrency 2 ./...

vuln:
	GOBIN=$(CURDIR)/bin go install -p 2 golang.org/x/vuln/cmd/govulncheck@v1.11.0
	GOOS=linux bin/govulncheck ./...

# Scans every commit on the current branch, so a secret that was added and then removed still fails.
secrets:
	$(GITLEAKS) git --redact --no-banner --log-opts=HEAD .

# Needs KUBECONFIG pointing at a real cluster.
crdcheck:
	hack/crdcheck/run.sh

# Needs KUBECONFIG pointing at a cluster with the chart installed, and stops its controller for a moment.
e2e:
	hack/e2e/run.sh

fmt:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "$$out"; echo "gofmt needed"; exit 1; fi

vet:
	go vet -p 2 ./...

test:
	go test -p 2 ./...

race:
	go test -race -p 2 ./...

build:
	@mkdir -p bin
	for b in $(BINS); do go build -p 2 -trimpath -ldflags "$(LDFLAGS)" -o bin/$$b ./cmd/$$b || exit 1; done

linux:
	@mkdir -p bin/linux-amd64
	for b in $(BINS); do CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -p 2 -trimpath -ldflags "$(LDFLAGS)" -o bin/linux-amd64/$$b ./cmd/$$b || exit 1; done

images: linux
	for i in $(IMAGES); do docker build --platform linux/amd64 --build-arg BIN=$$i -t $(REGISTRY)/$$i:$(VERSION) . || exit 1; done

push: images
	@echo "log in to $(firstword $(subst /, ,$(REGISTRY))) first (docker login or aws ecr get-login-password)"
	for i in $(IMAGES); do docker push $(REGISTRY)/$$i:$(VERSION) || exit 1; done

helm-lint:
	helm lint charts/modelwarm
	helm lint charts/modelwarm --set metrics.podMonitor.enabled=true,metrics.dashboard.enabled=true,coldstart.readLogs=false
