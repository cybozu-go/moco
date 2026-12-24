KUBERNETES_VERSION = 1.36.4

# Tool versions
# The MySQL Shell version is defined in Dockerfile and shared with it.
MYSQLSH_VERSION := $(shell awk -F= '/^ARG MYSQLSH_VERSION=/ {print $$2}' Dockerfile)
MYSQLSH_GLIBC_VERSION := $(shell awk -F= '/^ARG MYSQLSH_GLIBC_VERSION=/ {print $$2}' Dockerfile)
MYSQLSH_TARBALL := mysql-shell-$(MYSQLSH_VERSION)-linux-glibc$(MYSQLSH_GLIBC_VERSION)-x86-64bit.tar.gz

# Test tools
BIN_DIR := $(shell pwd)/bin
MYSQLSH_DIR := $(BIN_DIR)/mysql-shell
SUDO = sudo

# for envtest
export ENVTEST_KUBERNETES_VERSION=$(shell echo $(KUBERNETES_VERSION) | cut -d "." -f 1-2).0
export ENVTEST_ASSETS_DIR=$(BIN_DIR)

KUSTOMIZE := kustomize
HELM := helm
GORELEASER := goreleaser
YQ := yq
CONTROLLER_GEN := controller-gen
CRD_REF_DOCS := crd-ref-docs
MDBOOK := mdbook

PKG_LIST := zstd
ifneq ($(CI),true)
  # Don't install the mysql packages in GitHub Actions.
  # refs: https://github.com/actions/virtual-environments/pull/4674
  PKG_LIST := $(PKG_LIST) mysql-client mysql-server-core-8.0
endif

# Set the shell used to bash for better error handling.
SHELL = /bin/bash
.SHELLFLAGS = -e -o pipefail -c

# Produce CRDs that work back to Kubernetes 1.11 (no version conversion)
CRD_OPTIONS = "crd:crdVersions=v1,maxDescLen=50"

# for Go
GOOS = $(shell go env GOOS)
GOARCH = $(shell go env GOARCH)
SUFFIX =

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk commands is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: aqua-install ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	rm -rf charts/moco/templates/generated/
	mkdir -p charts/moco/templates/generated/crds/
	$(CONTROLLER_GEN) $(CRD_OPTIONS) rbac:roleName=manager-role webhook paths="./..." output:crd:artifacts:config=config/crd/bases
	$(KUSTOMIZE) build config/crd -o config/crd/tests # Outputs static CRDs for use with Envtest.
	$(KUSTOMIZE) build config/kustomize-to-helm/overlays/templates | $(YQ) e "." - > charts/moco/templates/generated/generated.yaml
	echo '{{- if .Values.crds.enabled }}' > charts/moco/templates/generated/crds/moco_crds.yaml
	$(KUSTOMIZE) build config/kustomize-to-helm/overlays/crds | $(YQ) e "." - >> charts/moco/templates/generated/crds/moco_crds.yaml
	echo '{{- end }}' >> charts/moco/templates/generated/crds/moco_crds.yaml

.PHONY: generate
generate: aqua-install ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: apidoc
apidoc: aqua-install $(wildcard api/*/*_types.go)
	$(CRD_REF_DOCS) --config=crd-ref-docs.yaml --source-path=api/v1beta2 --renderer=markdown --templates-dir=crd-ref-docs-templates --output-path=docs/crd_v1beta2.md

.PHONY: book
book: aqua-install
	rm -rf docs/book
	cd docs; $(MDBOOK) build

.PHONY: check-generate
check-generate:
	$(MAKE) manifests generate apidoc
	go mod tidy
	git diff --exit-code --name-only

.PHONY: clustering-envtest
clustering-envtest: aqua-install
	export MOCO_CHECK_INTERVAL=100ms; \
	export MOCO_CLONE_WAIT_DURATION=100ms; \
	go test -v -count 1 -race ./clustering -ginkgo.randomize-all -ginkgo.v -ginkgo.fail-fast $(if $(FOCUS),-ginkgo.focus="$(FOCUS)")

.PHONY: controller-envtest
controller-envtest: aqua-install
	export DEBUG_CONTROLLER=1; \
	go test -v -count 1 -race ./controllers -ginkgo.randomize-all -ginkgo.v -ginkgo.fail-fast $(if $(FOCUS),-ginkgo.focus="$(FOCUS)")

.PHONY: api-envtest
api-envtest: aqua-install
	go test -v -count 1 -race ./api/... -ginkgo.randomize-all -ginkgo.v $(if $(FOCUS),-ginkgo.focus="$(FOCUS)")

.PHONY: backup-envtest
backup-envtest: aqua-install
	go test -v -count 1 -race ./backup -ginkgo.randomize-all -ginkgo.v -ginkgo.fail-fast $(if $(FOCUS),-ginkgo.focus="$(FOCUS)")

.PHONY: envtest
envtest: aqua-install clustering-envtest controller-envtest api-envtest backup-envtest

.PHONY: test-dbop
test-dbop:
	-docker network create test-moco
	TEST_MYSQL=1 MYSQL_VERSION=$(MYSQL_VERSION) go test -v -count 1 -race ./pkg/dbop -ginkgo.v -ginkgo.randomize-all

.PHONY: test-bkop
test-bkop:
	@if [ -x $(MYSQLSH_DIR)/bin/mysqlsh ]; then : ; else echo 'Run "make setup" to prepare test tools.'; exit 1; fi
	-docker network create test-moco
	TEST_MYSQL=1 MYSQL_VERSION=$(MYSQL_VERSION) PATH=$(MYSQLSH_DIR)/bin:$$PATH go test -v -count 1 -race ./pkg/bkop -ginkgo.v -ginkgo.randomize-all

.PHONY: test
test: aqua-install
	go test -v -count 1 -race ./pkg/...
	go install ./...
	go vet ./...
	test -z $$(gofmt -s -l . | tee /dev/stderr)

.PHONY: lint
lint: aqua-install
	@golangci-lint run --timeout 5m

##@ Build

.PHONY: build
build:
	mkdir -p bin
	GOBIN=$(shell pwd)/bin go install ./cmd/...

.PHONY: release-build
release-build: aqua-install
	$(GORELEASER) build --snapshot --clean

.PHONY: release-manifests-build
release-manifests-build: aqua-install
	rm -rf build
	mkdir -p build
	$(KUSTOMIZE) build . > build/moco.yaml

.PHONY: aqua-install
aqua-install: ## Install tools managed by aqua
	aqua install

.PHONY: setup
setup:
	$(SUDO) apt-get update
	$(SUDO) apt-get install -y --no-install-recommends $(PKG_LIST)
	curl -o /tmp/mysqlsh.tar.gz -fsSL --retry 2 https://cdn.mysql.com/Downloads/MySQL-Shell/$(MYSQLSH_TARBALL) || curl -o /tmp/mysqlsh.tar.gz -fsSL --retry 2 https://cdn.mysql.com/archives/mysql-shell/$(MYSQLSH_TARBALL)
	rm -rf $(MYSQLSH_DIR)
	mkdir -p $(MYSQLSH_DIR)
	tar -xf /tmp/mysqlsh.tar.gz -C $(MYSQLSH_DIR) --strip-components=1
	rm -f /tmp/mysqlsh.tar.gz

.PHONY: lint-ci
lint-ci:
	zizmor --offline .github
	ghalint run
	ghalint act
	actionlint

.PHONY: pinact
pinact:
	pinact run --update --min-age 7 --verify
