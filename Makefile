# Common User-Settable Flags
# --------------------------
REGISTRY?=us-central1-docker.pkg.dev/k8s-staging-images/metrics-server
ARCH?=amd64
OS?=linux
BINARY_NAME?=metrics-server-$(OS)-$(ARCH)

ifeq ($(OS),windows)
BINARY_NAME:=$(BINARY_NAME).exe
endif

CONTAINER_CLI ?= docker
OUTPUT_DIR?=_output

# Release variables
# ------------------
GIT_COMMIT?=$(shell git rev-parse "HEAD^{commit}" 2>/dev/null)
GIT_TAG?=$(shell git describe --abbrev=0 --tags 2>/dev/null)
BUILD_DATE:=$(shell date -u +'%Y-%m-%dT%H:%M:%SZ')

# Consts
# ------
ALL_ARCHITECTURES=amd64 arm arm64 ppc64le s390x
export DOCKER_CLI_EXPERIMENTAL=enabled

ALL_BINARIES_PLATFORMS= $(addprefix linux/,$(ALL_ARCHITECTURES)) \
						darwin/amd64 \
						darwin/arm64 \
						windows/amd64 \
						windows/arm64

# Tools versions
# --------------
# Image builds use the go directive from go.mod.
GOLANG_VERSION:=$(shell awk '/^go /{print $$2; exit}' go.mod)
GOLANGCI_VERSION:=2.15.0
HELM_VERSION:=3.22.1
YQ_VERSION:=4.54.1

# Tools CLI
# ---------
ADDLICENSE_CLI ?= go tool github.com/google/addlicense
BENCHSTAT_CLI ?= go tool golang.org/x/perf/cmd/benchstat
LOGCHECK_CLI ?= go tool sigs.k8s.io/logtools/logcheck
MDTOC_CLI ?= go tool sigs.k8s.io/mdtoc
OPENAPIGEN_CLI ?= go tool k8s.io/kube-openapi/cmd/openapi-gen

# Computed variables
# ------------------
GOPATH:=$(shell go env GOPATH)
REPO_DIR:=$(shell pwd)

.PHONY: all
all: metrics-server

# Build Rules
# -----------

SRC_DEPS=$(shell find pkg cmd -type f -name "*.go") go.mod go.sum
CHECKSUM=$(shell md5sum $(SRC_DEPS) | md5sum | awk '{print $$1}')
PKG:=k8s.io/client-go/pkg
VERSION_LDFLAGS:=-X $(PKG)/version.gitVersion=$(GIT_TAG) -X $(PKG)/version.gitCommit=$(GIT_COMMIT) -X $(PKG)/version.buildDate=$(BUILD_DATE)
LDFLAGS:=-w $(VERSION_LDFLAGS)

metrics-server:
	OUTPUT_DIR=. BINARY_NAME=$@ $(MAKE) build

.PHONY: build
build: $(SRC_DEPS)
	@mkdir -p $(OUTPUT_DIR)
	GOARCH=$(ARCH) GOOS=$(OS) CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags "$(LDFLAGS)" -o "$(OUTPUT_DIR)/$(BINARY_NAME)" sigs.k8s.io/metrics-server/cmd/metrics-server

.PHONY: build-all
build-all:
	@for platform in $(ALL_BINARIES_PLATFORMS); do \
		OS="$${platform%/*}" ARCH="$${platform#*/}" $(MAKE) build; \
	done

# Image Rules
# -----------

CONTAINER_ARCH_TARGETS=$(addprefix container-,$(ALL_ARCHITECTURES))

.PHONY: print-golang-version
print-golang-version:
	@printf '%s' $(GOLANG_VERSION)

.PHONY: container
container:
	# Pull the base image explicitly so GCB builds can use the local cache.
	${CONTAINER_CLI} pull golang:$(GOLANG_VERSION)
	${CONTAINER_CLI} build -t $(REGISTRY)/metrics-server-$(ARCH):$(CHECKSUM) --build-arg GOLANG_VERSION=$(GOLANG_VERSION) --build-arg ARCH=$(ARCH) --build-arg GIT_TAG=$(GIT_TAG) --build-arg GIT_COMMIT=$(GIT_COMMIT) .

.PHONY: container-all
container-all: $(CONTAINER_ARCH_TARGETS);

.PHONY: $(CONTAINER_ARCH_TARGETS)
$(CONTAINER_ARCH_TARGETS): container-%:
	ARCH=$* $(MAKE) container

# Official Container Push Rules
# -----------------------------

PUSH_ARCH_TARGETS=$(addprefix push-,$(ALL_ARCHITECTURES))

.PHONY: push
push: container
	${CONTAINER_CLI} tag $(REGISTRY)/metrics-server-$(ARCH):$(CHECKSUM) $(REGISTRY)/metrics-server-$(ARCH):$(GIT_TAG)
	${CONTAINER_CLI} push $(REGISTRY)/metrics-server-$(ARCH):$(GIT_TAG)

.PHONY: push-all
push-all: $(PUSH_ARCH_TARGETS) push-multi-arch;

.PHONY: $(PUSH_ARCH_TARGETS)
$(PUSH_ARCH_TARGETS): push-%:
	ARCH=$* $(MAKE) push

.PHONY: push-multi-arch
push-multi-arch:
	${CONTAINER_CLI} manifest create --amend $(REGISTRY)/metrics-server:$(GIT_TAG) $(shell echo $(ALL_ARCHITECTURES) | sed -e "s~[^ ]*~$(REGISTRY)/metrics-server\-&:$(GIT_TAG)~g")
	@for arch in $(ALL_ARCHITECTURES); do ${CONTAINER_CLI} manifest annotate --arch $${arch} $(REGISTRY)/metrics-server:$(GIT_TAG) $(REGISTRY)/metrics-server-$${arch}:${GIT_TAG}; done
	${CONTAINER_CLI} manifest push --purge $(REGISTRY)/metrics-server:$(GIT_TAG)

# Helm rules
# ----------

HELM ?= $(GOPATH)/bin/helm
YQ ?= $(GOPATH)/bin/yq
HELM_CHART_DIR ?= charts/metrics-server
HELM_CHART_REPO ?= $(REGISTRY)/charts

HAS_HELM_VERSION:=$(shell $(HELM) version --short 2>/dev/null)
.PHONY: helm
helm:
ifneq ($(HAS_HELM_VERSION), v$(HELM_VERSION))
	go install -ldflags "-X helm.sh/helm/v3/internal/version.version=v$(HELM_VERSION)" helm.sh/helm/v3/cmd/helm@v$(HELM_VERSION)
endif

HAS_YQ_VERSION:=$(shell $(YQ) --version 2>/dev/null | awk '{print $$NF}')
.PHONY: yq
yq:
ifneq ($(HAS_YQ_VERSION), v$(YQ_VERSION))
	go install github.com/mikefarah/yq/v4@v$(YQ_VERSION)
endif

.PHONY: package-helm
package-helm: helm
	$(HELM) package $(HELM_CHART_DIR) -d $(OUTPUT_DIR)

.PHONY: push-helm
push-helm: package-helm yq
	chart_version=$$($(YQ) eval '.version' $(HELM_CHART_DIR)/Chart.yaml); \
	$(HELM) push $(OUTPUT_DIR)/metrics-server-$${chart_version}.tgz oci://$(HELM_CHART_REPO)

# Release rules
# -------------

# Prerequisite: a GPG key configured for git signing (git tag -s).
.PHONY: release-tag
release-tag:
	@printf "Enter release tag (e.g. v0.9.2): "; \
	read tag </dev/tty; \
	if [ -z "$$tag" ]; then \
		echo "Release tag is required"; \
		exit 1; \
	fi; \
	git tag -s "$$tag" -m "$$tag"; \
	if git verify-tag "$$tag"; then \
		echo "Tag $$tag verified"; \
	else \
		echo "Tag $$tag verification failed"; \
		exit 1; \
	fi; \
	printf "Push tag $$tag to github? [y/N] "; \
	read confirm </dev/tty; \
	if [ "$$confirm" = "y" ] || [ "$$confirm" = "Y" ]; then \
		echo "Pushing tag $$tag to github"; \
		git push git@github.com:kubernetes-sigs/metrics-server.git "$$tag"; \
	else \
		echo "Aborted (local tag $$tag kept)"; \
		exit 1; \
	fi

.PHONY: release-manifests
release-manifests:
	mkdir -p $(OUTPUT_DIR)
	kubectl kustomize manifests/overlays/release > $(OUTPUT_DIR)/components.yaml
	kubectl kustomize manifests/overlays/release-ha > $(OUTPUT_DIR)/high-availability.yaml
	kubectl kustomize manifests/overlays/release-ha-1.21+ > $(OUTPUT_DIR)/high-availability-1.21+.yaml


# fuzz tests
# ----------

.PHONY: test-fuzz
test-fuzz:
	GO111MODULE=on GOARCH=$(ARCH) go test --test.short -race -fuzz=Fuzz_decodeBatchPrometheusFormat -fuzztime 900s -timeout 10s ./pkg/scraper/client/resource/
	GO111MODULE=on GOARCH=$(ARCH) go test --test.short -race -fuzz=Fuzz_decodeBatchRandom -fuzztime 900s -timeout 10s ./pkg/scraper/client/resource/
# Unit tests
# ----------
.PHONY: test-unit
test-unit:
	GO111MODULE=on GOARCH=$(ARCH) go test --test.short -race ./pkg/... ./cmd/...

# Benchmarks
# ----------

HAS_BENCH_STORAGE=$(wildcard ./$(OUTPUT_DIR)/bench_storage.txt)

.PHONY: bench-storage
bench-storage:
	@mkdir -p $(OUTPUT_DIR)
ifneq ("$(HAS_BENCH_STORAGE)","")
	@mv $(OUTPUT_DIR)/bench_storage.txt $(OUTPUT_DIR)/bench_storage.old.txt
endif
	@go test ./pkg/storage/ -bench=. -run=^$ -benchmem -count 5 -timeout 1h | tee $(OUTPUT_DIR)/bench_storage.txt
ifeq ("$(HAS_BENCH_STORAGE)","")
	@cp $(OUTPUT_DIR)/bench_storage.txt $(OUTPUT_DIR)/bench_storage.old.txt
endif
	@echo
	@echo 'Comparing versus previous run. When optimizing copy everything below this line and include in PR description.'
	@echo
	${BENCHSTAT_CLI} $(OUTPUT_DIR)/bench_storage.old.txt $(OUTPUT_DIR)/bench_storage.txt

# Image tests
# ------------

.PHONY: test-image
test-image: container
	CONTAINER_CLI=${CONTAINER_CLI} IMAGE=$(REGISTRY)/metrics-server-$(ARCH):$(CHECKSUM) EXPECTED_ARCH=$(ARCH) EXPECTED_VERSION=$(GIT_TAG) ./test/test-image.sh


.PHONY: test-image-all
test-image-all:
	@set -e;for arch in $(ALL_ARCHITECTURES); do ARCH=$${arch} $(MAKE) test-image; done

# E2e tests
# -----------

.PHONY: test-e2e
test-e2e: test-e2e-1.37

.PHONY: test-e2e-all
test-e2e-all: test-e2e-1.37 test-e2e-1.36 test-e2e-1.35

.PHONY: test-e2e-1.37
test-e2e-1.37:
	NODE_IMAGE=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5 KIND_CONFIG="${PWD}/test/kind-config.yaml" ./test/test-e2e.sh

.PHONY: test-e2e-1.36
test-e2e-1.36:
	NODE_IMAGE=kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed KIND_CONFIG="${PWD}/test/kind-config.yaml" ./test/test-e2e.sh

.PHONY: test-e2e-1.35
test-e2e-1.35:
	NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0 KIND_CONFIG="${PWD}/test/kind-config.yaml" ./test/test-e2e.sh

.PHONY: test-e2e-ha
test-e2e-ha:
	SKAFFOLD_PROFILE="test-ha" $(MAKE) test-e2e

.PHONY: test-e2e-ha-all
test-e2e-ha-all:
	SKAFFOLD_PROFILE="test-ha" $(MAKE) test-e2e-all

.PHONY: test-e2e-helm
test-e2e-helm:
	SKAFFOLD_PROFILE="helm" $(MAKE) test-e2e

.PHONY: test-e2e-helm-all
test-e2e-helm-all:
	SKAFFOLD_PROFILE="helm" $(MAKE) test-e2e-all

# Static analysis
# ---------------

.PHONY: verify
verify: verify-licenses verify-lint verify-toc verify-deps verify-generated verify-structured-logging

.PHONY: update
update: update-licenses update-lint update-toc update-deps update-generated

# License
# -------

.PHONY: verify-licenses
verify-licenses:
	find -type f -name "*.go" ! -path "*/vendor/*" | xargs ${ADDLICENSE_CLI} -check || (echo 'Run "make update"' && exit 1)

.PHONY: update-licenses
update-licenses:
	find -type f -name "*.go" ! -path "*/vendor/*" | xargs ${ADDLICENSE_CLI} -c "The Kubernetes Authors."

# Lint
# ----

.PHONY: verify-lint
verify-lint: golangci
	$(GOPATH)/bin/golangci-lint run || (echo 'Run "make update"' && exit 1)

.PHONY: update-lint
update-lint: golangci
	$(GOPATH)/bin/golangci-lint run --fix

HAS_GOLANGCI_VERSION:=$(shell $(GOPATH)/bin/golangci-lint version --short 2>/dev/null)
.PHONY: golangci
golangci:
ifneq ($(HAS_GOLANGCI_VERSION), $(GOLANGCI_VERSION))
	curl -sSfL https://golangci-lint.run/install.sh | sh -s -- -b $(GOPATH)/bin v$(GOLANGCI_VERSION)
endif

# Table of Contents
# -----------------

docs_with_toc=FAQ.md KNOWN_ISSUES.md

.PHONY: verify-toc
verify-toc: $(docs_with_toc)
	${MDTOC_CLI} --inplace --dryrun $(docs_with_toc)

.PHONY: update-toc
update-toc: $(docs_with_toc)
	${MDTOC_CLI} --inplace $(docs_with_toc)

# Structured Logging
# -----------------

.PHONY: verify-structured-logging
verify-structured-logging:
	${LOGCHECK_CLI} ./... || (echo 'Fix structured logging' && exit 1)

# Dependencies
# ------------

.PHONY: update-deps
update-deps:
	go mod tidy

.PHONY: verify-deps
verify-deps:
	go mod verify
	go mod tidy
	@git diff --exit-code -- go.mod go.sum

# Generated
# ---------

generated_files=pkg/api/generated/openapi/zz_generated.openapi.go

.PHONY: verify-generated
verify-generated: update-generated
	@git diff --exit-code -- $(generated_files)

.PHONY: update-generated
update-generated:
	# pkg/api/generated/openapi/zz_generated.openapi.go
	${OPENAPIGEN_CLI}\
		--output-pkg github.com/kubernetes-sigs/metrics-server/pkg/api/generated/openapi/\
		--output-file=zz_generated.openapi.go\
		--output-dir=$(REPO_DIR)/pkg/api/generated/openapi\
		--go-header-file $(REPO_DIR)/scripts/boilerplate.go.txt\
		--report-filename /dev/null\
		k8s.io/metrics/pkg/apis/metrics/v1 k8s.io/metrics/pkg/apis/metrics/v1beta1 k8s.io/apimachinery/pkg/apis/meta/v1 k8s.io/apimachinery/pkg/api/resource k8s.io/apimachinery/pkg/version

# Deprecated
# ----------

# Remove when CI is migrated
lint: verify
test-version: test-image-all

# Clean
# -----

.PHONY: clean
clean:
	rm -rf $(OUTPUT_DIR)
