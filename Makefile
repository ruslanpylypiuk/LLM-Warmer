# P is the -p of go build, vet and test, and golangci-lint's --concurrency. 2 keeps peak memory low on the dev laptop; CI
# sets it to its core count.
P ?= 2
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
PUBLIC_REGISTRY := ghcr.io/ruslanpylypiuk/llm-warmer
REGISTRY ?= $(PUBLIC_REGISTRY)
LDFLAGS := -s -w -X main.version=$(VERSION)
BINS := controller agent mwctl
IMAGES := controller agent
# The Linux architectures make linux builds. The release builds amd64 and arm64.
ARCHES ?= amd64
# The platforms make dist builds mwctl for, for a release.
DIST_PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
CONTROLLER_GEN := go run -p $(P) sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0
GITLEAKS := go run -p $(P) github.com/zricethezav/gitleaks/v8@v8.30.1
GENERATED = api/v1alpha1/zz_generated.deepcopy.go charts/modelwarm/crds/*.yaml

.PHONY: check lint vuln secrets fmt vet test race build linux images push dist release-check helm-lint generate manifests generated-fresh crdcheck e2e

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
	GOOS=linux CGO_ENABLED=0 golangci-lint run --concurrency $(P) ./...

vuln:
	GOBIN=$(CURDIR)/bin go install -p $(P) golang.org/x/vuln/cmd/govulncheck@v1.11.0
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
	go vet -p $(P) ./...

# COVERPROFILE, if set, names a file for the coverage profile.
test:
	go test -p $(P) $(if $(COVERPROFILE),-coverprofile=$(COVERPROFILE)) ./...

race:
	go test -race -p $(P) ./...

build:
	@mkdir -p bin
	for b in $(BINS); do go build -p $(P) -trimpath -ldflags "$(LDFLAGS)" -o bin/$$b ./cmd/$$b || exit 1; done

linux:
	for a in $(ARCHES); do \
		mkdir -p bin/linux-$$a; \
		for b in $(BINS); do CGO_ENABLED=0 GOOS=linux GOARCH=$$a go build -p $(P) -trimpath -ldflags "$(LDFLAGS)" -o bin/linux-$$a/$$b ./cmd/$$b || exit 1; done; \
	done

images: linux
	for i in $(IMAGES); do docker build --platform linux/amd64 --build-arg BIN=$$i -t $(REGISTRY)/$$i:$(VERSION) . || exit 1; done

# Pushes to a registry of your own. Only the release workflow publishes to the public one.
push:
	@[ "$(REGISTRY)" != "$(PUBLIC_REGISTRY)" ] || { echo "only .github/workflows/release.yaml publishes to $(PUBLIC_REGISTRY); set REGISTRY to your own"; exit 1; }
	@echo "log in to $(firstword $(subst /, ,$(REGISTRY))) first (docker login or aws ecr get-login-password)"
	$(MAKE) images
	for i in $(IMAGES); do docker push $(REGISTRY)/$$i:$(VERSION) || exit 1; done

# mwctl for each of DIST_PLATFORMS, and their sha256 sums, for a GitHub release.
dist:
	@mkdir -p dist
	for p in $(DIST_PLATFORMS); do \
		CGO_ENABLED=0 GOOS=$${p%/*} GOARCH=$${p#*/} go build -p $(P) -trimpath -ldflags "$(LDFLAGS)" -o dist/mwctl-$${p%/*}-$${p#*/} ./cmd/mwctl || exit 1; \
	done
	cd dist && shasum -a 256 $(foreach p,$(DIST_PLATFORMS),mwctl-$(subst /,-,$(p))) > sha256sums.txt

# Fails unless TAG, such as v0.1.0, is v and then both the chart's version and its appVersion.
release-check:
	@[ -n "$(TAG)" ] || { echo "set TAG, such as TAG=v0.1.0"; exit 1; }
	@want="$(patsubst v%,%,$(TAG))"; \
	[ "v$$want" = "$(TAG)" ] || { echo "tag $(TAG) does not start with v"; exit 1; }; \
	for field in version appVersion; do \
		got=$$(awk -v f="$$field:" '$$1 == f {gsub(/"/, "", $$2); print $$2}' charts/modelwarm/Chart.yaml); \
		[ "$$got" = "$$want" ] || { echo "tag $(TAG) needs chart $$field $$want, but Chart.yaml has \"$$got\""; exit 1; }; \
	done; \
	echo "tag $(TAG) matches the chart's version and appVersion"

helm-lint:
	helm lint charts/modelwarm
	helm lint charts/modelwarm --set metrics.podMonitor.enabled=true,metrics.dashboard.enabled=true,coldstart.readLogs=false,compileCache.enabled=true
	helm lint charts/modelwarm --kube-version 1.35.0 --set imageWarm.enabled=true
