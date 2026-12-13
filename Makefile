PROJECT ?= purelb
REPO ?= ko.local

PREFIX ?= ${PROJECT}
REGISTRY_IMAGE ?= ${REPO}/${PREFIX}
SUFFIX ?= v0.0.0-dev
MANIFEST_SUFFIX ?= ${SUFFIX}
COMMANDS = $(shell find cmd -maxdepth 1 -mindepth 1 -type d)
NETBOX_USER_TOKEN = no-op
NETBOX_BASE_URL = http://192.168.1.40:30080/
GOBGP_IMAGE     ?= ghcr.io/purelb/k8gobgp
GOBGP_TAG       ?= v0.2.9
GOBGP_IMAGE_TAG ?= 0.2.9
# Where fetch-gobgp-crd writes the CRDs; check-deps points it at a temp dir.
GOBGP_CRD_DIR   ?= deployments/components/gobgp
CRDS = deployments/crds/purelb.io_lbnodeagents.yaml deployments/crds/purelb.io_servicegroups.yaml \
	deployments/crds/purelb.io_egresses.yaml deployments/crds/purelb.io_clusteregresses.yaml \
	deployments/crds/purelb.io_egressendpoints.yaml deployments/crds/purelb.io_egressaddresses.yaml deployments/crds/purelb.io_egressmembers.yaml \
	deployments/crds/purelb.io_egressnodestates.yaml

# Helm RBAC templates whose rules `make helm` injects from a kustomize
# source: <template>:<marker>:<source>.
HELM_RBAC_SOURCES = \
	gobgp-rbac.yaml:INJECT_RBAC_RULES:deployments/components/gobgp/gobgp-rbac.yaml \
	egress-rbac.yaml:INJECT_EGRESS_ALLOCATOR_RULES:deployments/components/egress/egress-allocator-rbac.yaml \
	egress-rbac.yaml:INJECT_EGRESS_LBNODEAGENT_RULES:deployments/components/egress/egress-lbnodeagent-rbac.yaml

# Tools that we use.
CONTROLLER_GEN = go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.18.0
KUSTOMIZE = go run sigs.k8s.io/kustomize/kustomize/v4@v4.5.2
HELM = go run helm.sh/helm/v3/cmd/helm@v3.11
# Hugo Book theme requires Hugo extended (SCSS). Install from
# https://github.com/gohugoio/hugo/releases -- go run cannot build extended.
HUGO = hugo
KO = go run github.com/google/ko@v0.17.1

##@ Default Goal
.PHONY: help
help: ## Display help message
	@echo "Usage:\n  make <goal> [VAR=value ...]"
	@echo "\nVariables"
	@echo "  PREFIX Docker tag prefix (useful to set the docker registry)"
	@echo "  SUFFIX Docker tag suffix (the part after ':')"
	@awk 'BEGIN {FS = "[:=].*##"}; \
		/^[A-Z]+=.*?##/ { printf "  %-15s %s\n", $$1, $$2 } \
		/^[%a-zA-Z0-9_-]+:.*?##/ { printf "  %-15s %s\n", $$1, $$2 } \
		/^##@/ { printf "\n%s\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development Goals
all: check crd image ## Build it all!

.PHONY: check
check: generate check-deps check-helm-rbac-source check-helm-render check-gofmt check-egress-imports check-manifest-variants check-client-plurals ## Run "short" tests + bundled-dep consistency check
	go vet ./...
	go test -race -short ./...

.PHONY: test-coverage
test-coverage: ## Run tests with coverage and print the total
	go test -short -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

.PHONY: check-gofmt
check-gofmt: ## Fail if any tracked Go source is not gofmt-clean
	@unformatted=$$(gofmt -l ./api ./cmd ./internal ./pkg 2>/dev/null); \
	if [ -n "$$unformatted" ]; then \
		echo "These files are not gofmt-clean; run: gofmt -w <file>"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

.PHONY: check-client-plurals
check-client-plurals: generate crd ## Fail if a generated client's resource name differs from its CRD's plural
	hack/check-client-plurals.sh

.PHONY: check-manifest-variants
check-manifest-variants: crd ## Build every kustomize install variant and check what it contains
	KUSTOMIZE="$(KUSTOMIZE)" hack/check-manifest-variants.sh

.PHONY: check-egress-imports
check-egress-imports: ## Fail if a core package depends on egress (use internal/egresshook)
	hack/check-egress-imports.sh

.PHONY: image
image: generate ## Build executables and containers
	KO_DOCKER_REPO=${REGISTRY_IMAGE} TAG=${SUFFIX} ${KO} build --base-import-paths --tags=${SUFFIX} ./cmd/allocator
	KO_DOCKER_REPO=${REGISTRY_IMAGE} TAG=${SUFFIX} ${KO} build --base-import-paths --tags=${SUFFIX} ./cmd/lbnodeagent

.PHONY: image-test-sidecar
image-test-sidecar: ## Build/push the sample external-IPAM sidecar used by the ipam-external e2e
	# Deliberately NOT part of `make image`: this is test scaffolding, not
	# a shipped component. It has its own target because the e2e suite
	# defaults to ghcr.io/purelb/purelb/test-sidecar:latest, and until
	# this existed that image was published by nothing in this repo -- so
	# the ipam-external suite could not run out of the box at all.
	KO_DOCKER_REPO=${REGISTRY_IMAGE} TAG=${SUFFIX} ${KO} build --base-import-paths --tags=${SUFFIX} ./cmd/test-sidecar

.PHONY: plugin
plugin: ## Build kubectl-purelb plugin binary
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(SUFFIX) -X main.commit=$(shell git rev-parse --short HEAD)" -o kubectl-purelb ./cmd/kubectl-purelb

.PHONY: run-%
run-%:  ## Run PureLB command locally (e.g., 'make run-allocator')
	go run ./cmd/$(subst run-,,$@)

.PHONY: clean-gen
clean-gen:  ## Delete generated files
	rm -fr pkg/generated/
	rm -f pkg/apis/purelb/v2/zz_generated.deepcopy.go
	rm -fr deployments/${PROJECT}-*.yaml

.PHONY: generate
generate:  ## Generate client-side stubs for our custom resources
	go mod download
	hack/update-codegen.sh

# proto regenerates the sidecar IPAM gRPC stubs from api/ipam/v1/ipam.proto.
# Intentionally NOT a dependency of `generate`/`check`: those run in CI,
# which doesn't have protoc installed. The generated stubs are committed
# and reviewed; run `make proto` manually when ipam.proto changes.
# Requires protoc on PATH plus pinned plugins (installed below via go run
# is not possible since protoc needs executable plugins on PATH, so we pin
# the versions here for documentation and install them on demand).
PROTOC_GEN_GO_VERSION := v1.36.11
PROTOC_GEN_GO_GRPC_VERSION := v1.6.0
.PHONY: proto
proto:  ## Regenerate sidecar IPAM gRPC stubs (needs protoc on PATH)
	go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)
	PATH="$(shell go env GOPATH)/bin:$$PATH" protoc \
	  --go_out=. --go_opt=module=purelb.io \
	  --go-grpc_out=. --go-grpc_opt=module=purelb.io \
	  api/ipam/v1/ipam.proto

# The address guard eBPF object. Like `proto`, not part of `generate`/
# `check`: the generated .go/.o are committed, and the bpf-generate CI job
# rebuilds them in the same pinned image and fails on any byte difference.
# Needs Docker. Runs as the invoking user so the outputs aren't root-owned.
# hack/bpf-builder.ref names the image; BPF_BUILDER=<image> tries another.
BPF_BUILDER = $(shell cat hack/bpf-builder.ref)
.PHONY: bpf bpf-builder-check bpf-builder-pin
# Each object builds from its own package directory: clang embeds the
# source path in the object's BTF, so the directory is part of the bytes.
BPF_PKGS := internal/addrguard internal/egress/datapath
bpf:  ## Regenerate the address guard and egress eBPF objects (needs Docker)
	for pkg in $(BPF_PKGS); do \
	  docker run --rm --user $$(id -u):$$(id -g) \
	    -e HOME=/tmp -e GOCACHE=/tmp/gocache -e GOTOOLCHAIN=local \
	    -e GOMODCACHE=/gomodcache -v $$(go env GOMODCACHE):/gomodcache \
	    -v $(CURDIR):/src -w /src/$$pkg \
	    $(BPF_BUILDER) go generate ./... || exit 1; \
	done

bpf-builder-check: ## Fail if hack/bpf-builder.ref isn't the published image of hack/bpf-builder, or go.mod's Go isn't the image's
	hack/bpf-builder.sh check

bpf-builder-pin: ## Point hack/bpf-builder.ref at the image CI published for the committed hack/bpf-builder
	hack/bpf-builder.sh pin

.PHONY: bpf-vm-test
bpf-vm-test: generate ## Run the address guard BPF tests on a kernel matrix in VMs (needs qemu, KVM)
	hack/bpf-vm/test.sh

# Always regenerated, because the stamp depends on SUFFIX as well as the
# types. The stamp (purelb.io/crd-version) lets the binaries and the chart
# tell that the cluster's CRDs belong to another release.
.PHONY: crd
crd: ## Generate CRDs from golang api structs, stamped with SUFFIX
	$(CONTROLLER_GEN) crd paths="./pkg/apis/..." output:crd:artifacts:config=deployments/crds
	hack/stamp-crd-version.py "${SUFFIX}" $(CRDS)

.PHONY: check-crd-compat
check-crd-compat: ## Fail if the CRDs changed incompatibly since BASE (a git ref)
	CONTROLLER_GEN="$(CONTROLLER_GEN)" hack/check-crd-compat.sh "$(BASE)"

.ONESHELL:
.PHONY: manifest
manifest: CACHE != mktemp
manifest:  ## Generate deployment manifest (with samples and k8gobgp)
	cd deployments/samples-with-gobgp
# cache kustomization.yaml because "kustomize edit" modifies it
	cp kustomization.yaml ${CACHE}
	$(KUSTOMIZE) edit set image ghcr.io/purelb/purelb/allocator=${REGISTRY_IMAGE}/allocator:${SUFFIX} ghcr.io/purelb/purelb/lbnodeagent=${REGISTRY_IMAGE}/lbnodeagent:${SUFFIX} ghcr.io/purelb/k8gobgp=${GOBGP_IMAGE}:${GOBGP_IMAGE_TAG}
	$(KUSTOMIZE) build . > ../${PROJECT}-${MANIFEST_SUFFIX}.yaml
# restore kustomization.yaml
	cp ${CACHE} kustomization.yaml

.ONESHELL:
.PHONY: install-manifest
install-manifest: CACHE != mktemp
install-manifest: crd  ## Generate standalone install.yaml manifest (with k8gobgp and egress)
	cd deployments/with-gobgp-egress
# cache kustomization.yaml because "kustomize edit" modifies it
	cp kustomization.yaml ${CACHE}
	$(KUSTOMIZE) edit set image ghcr.io/purelb/purelb/allocator=${REGISTRY_IMAGE}/allocator:${SUFFIX} ghcr.io/purelb/purelb/lbnodeagent=${REGISTRY_IMAGE}/lbnodeagent:${SUFFIX} ghcr.io/purelb/k8gobgp=${GOBGP_IMAGE}:${GOBGP_IMAGE_TAG}
# the egress component reads its CRDs from ../../crds
	$(KUSTOMIZE) build --load-restrictor LoadRestrictionsNone . > ../install-${MANIFEST_SUFFIX}.yaml
# restore kustomization.yaml
	cp ${CACHE} kustomization.yaml

.ONESHELL:
.PHONY: install-manifest-noegress
install-manifest-noegress: CACHE != mktemp
install-manifest-noegress: crd  ## Generate standalone install.yaml manifest with k8gobgp, without egress
	cd deployments/with-gobgp
# cache kustomization.yaml because "kustomize edit" modifies it
	cp kustomization.yaml ${CACHE}
	$(KUSTOMIZE) edit set image ghcr.io/purelb/purelb/allocator=${REGISTRY_IMAGE}/allocator:${SUFFIX} ghcr.io/purelb/purelb/lbnodeagent=${REGISTRY_IMAGE}/lbnodeagent:${SUFFIX} ghcr.io/purelb/k8gobgp=${GOBGP_IMAGE}:${GOBGP_IMAGE_TAG}
	$(KUSTOMIZE) build . > ../install-noegress-${MANIFEST_SUFFIX}.yaml
# restore kustomization.yaml
	cp ${CACHE} kustomization.yaml

.ONESHELL:
.PHONY: manifest-nobgp
manifest-nobgp: CACHE != mktemp
manifest-nobgp:  ## Generate deployment manifest without k8gobgp (with samples)
	cd deployments/samples
# cache kustomization.yaml because "kustomize edit" modifies it
	cp kustomization.yaml ${CACHE}
	$(KUSTOMIZE) edit set image ghcr.io/purelb/purelb/allocator=${REGISTRY_IMAGE}/allocator:${SUFFIX} ghcr.io/purelb/purelb/lbnodeagent=${REGISTRY_IMAGE}/lbnodeagent:${SUFFIX}
	$(KUSTOMIZE) build . > ../${PROJECT}-nobgp-${MANIFEST_SUFFIX}.yaml
# restore kustomization.yaml
	cp ${CACHE} kustomization.yaml

.ONESHELL:
.PHONY: install-manifest-nobgp
install-manifest-nobgp: CACHE != mktemp
install-manifest-nobgp: crd  ## Generate standalone install.yaml without k8gobgp or egress
	cd deployments/default
# cache kustomization.yaml because "kustomize edit" modifies it
	cp kustomization.yaml ${CACHE}
	$(KUSTOMIZE) edit set image ghcr.io/purelb/purelb/allocator=${REGISTRY_IMAGE}/allocator:${SUFFIX} ghcr.io/purelb/purelb/lbnodeagent=${REGISTRY_IMAGE}/lbnodeagent:${SUFFIX}
	$(KUSTOMIZE) build . > ../install-nobgp-${MANIFEST_SUFFIX}.yaml
# restore kustomization.yaml
	cp ${CACHE} kustomization.yaml

.PHONY: install-crds
install-crds: crd  ## Generate CRDs-only install manifest (with k8gobgp and egress CRDs)
	$(KUSTOMIZE) build --load-restrictor LoadRestrictionsNone deployments/crds-all > deployments/install-crds-${MANIFEST_SUFFIX}.yaml

.PHONY: install-crds-noegress
install-crds-noegress: crd  ## Generate CRDs-only install manifest (with k8gobgp CRDs, without egress)
	$(KUSTOMIZE) build --load-restrictor LoadRestrictionsNone deployments/crds-noegress > deployments/install-crds-noegress-${MANIFEST_SUFFIX}.yaml

.PHONY: install-crds-nobgp
install-crds-nobgp: crd  ## Generate CRDs-only install manifest (PureLB CRDs only, without egress)
	$(KUSTOMIZE) build deployments/crds > deployments/install-crds-nobgp-${MANIFEST_SUFFIX}.yaml

.PHONY: fetch-gobgp-crd
fetch-gobgp-crd:  ## Fetch CRDs from k8gobgp ${GOBGP_TAG} release (writes 1 file per CRD)
	@set -e
	TMP=$$(mktemp -d)
	trap 'rm -rf $$TMP' EXIT
	curl -fsSL https://github.com/purelb/k8gobgp/releases/download/${GOBGP_TAG}/install.yaml \
	  | $(KUSTOMIZE) cfg grep "kind=CustomResourceDefinition" > $$TMP/all.yaml
	# Known CRDs to extract by name. Add a new line here when k8gobgp adds a new CRD.
	# Note: dots in the value must be escaped (\.) — kustomize cfg grep treats unescaped
	# dots as path separators. Single-quote the pattern to keep backslashes intact.
	$(KUSTOMIZE) cfg grep 'metadata.name=configs\.bgp\.purelb\.io' < $$TMP/all.yaml \
	  > $(GOBGP_CRD_DIR)/gobgp-bgpconfig-crd.yaml
	$(KUSTOMIZE) cfg grep 'metadata.name=bgpnodestatuses\.bgp\.purelb\.io' < $$TMP/all.yaml \
	  > $(GOBGP_CRD_DIR)/gobgp-bgpnodestatus-crd.yaml
	# Validation: count CRDs in input vs total in outputs. If mismatch, fail loudly.
	IN=$$(grep -cE "^kind: CustomResourceDefinition" $$TMP/all.yaml)
	OUT=$$(grep -chE "^kind: CustomResourceDefinition" $(GOBGP_CRD_DIR)/gobgp-*-crd.yaml | paste -sd+ - | bc)
	if [ "$$IN" != "$$OUT" ]; then
	  echo "ERROR: $$IN CRDs in upstream install.yaml but only $$OUT extracted by name." >&2
	  echo "       k8gobgp likely added a new CRD. Add a per-name 'kustomize cfg grep' line" >&2
	  echo "       to fetch-gobgp-crd in the Makefile and re-run." >&2
	  exit 1
	fi
	echo "OK: extracted $$IN CRD(s) from k8gobgp ${GOBGP_TAG}"

.PHONY: check-helm-render
check-helm-render:  ## Render the chart's address guard pieces and check them
	HELM="$(HELM)" hack/check-helm-render.sh

.PHONY: check-helm-rbac-source
check-helm-rbac-source:  ## Verify Helm RBAC templates inject rules from kustomize sources
	@set -e
	for t in ${HELM_RBAC_SOURCES}; do
	  tpl=$${t%%:*}; rest=$${t#*:}; marker=$${rest%%:*}; src=$${rest#*:}
	  HELM_TPL=build/helm/purelb/templates/$$tpl
	  if ! grep -q "@@$${marker}@@" $$HELM_TPL; then
	    echo "ERROR: @@$${marker}@@ marker missing from $$HELM_TPL." >&2
	    echo "       The marker is required so 'make helm' can inject rules from" >&2
	    echo "       $$src (the single source of truth)." >&2
	    exit 1
	  fi
	  INLINE=$$(awk '/^rules:$$/{f=1; next} /^---$$/{f=0} f' $$HELM_TPL | grep -c '^- apiGroups:' || true)
	  if [ "$$INLINE" != "0" ]; then
	    echo "ERROR: $$INLINE inline rule(s) found in $$HELM_TPL." >&2
	    echo "       Rules must live ONLY in $$src." >&2
	    echo "       Edit there; 'make helm' will inject them at chart-package time." >&2
	    exit 1
	  fi
	done
	echo "OK: Helm RBAC templates use kustomize sources"

.PHONY: check-deps
check-deps:  ## Verify bundled k8gobgp CRDs and every version pin match GOBGP_TAG
	@set -e
	# Pins: the image tag appears in four places; all must agree.
	[ "${GOBGP_TAG}" = "v${GOBGP_IMAGE_TAG}" ] || { echo "ERROR: GOBGP_TAG ${GOBGP_TAG} != v${GOBGP_IMAGE_TAG}" >&2; exit 1; }
	for pin in 'build/helm/purelb/values.yaml:tag: "${GOBGP_IMAGE_TAG}"' \
	           'deployments/components/gobgp/gobgp-patch.yaml:image: ghcr.io/purelb/k8gobgp:${GOBGP_IMAGE_TAG}' \
	           'website/content/docs/reference/helm-values/_index.md:`gobgp.image.tag` | string | `"${GOBGP_IMAGE_TAG}"`'; do
	  file=$${pin%%:*}; want=$${pin#*:}
	  grep -qF "$$want" "$$file" || { echo "ERROR: $$file does not pin k8gobgp ${GOBGP_IMAGE_TAG} (expected: $$want)" >&2; exit 1; }
	done
	# CRDs: re-extract from the release exactly as fetch-gobgp-crd does and
	# compare CONTENT -- a schema change keeps the CRD names the same.
	TMP=$$(mktemp -d)
	trap 'rm -rf $$TMP' EXIT
	echo "check-deps: fetching k8gobgp ${GOBGP_TAG} CRDs..."
	$(MAKE) --no-print-directory fetch-gobgp-crd GOBGP_CRD_DIR=$$TMP >/dev/null
	for f in gobgp-bgpconfig-crd.yaml gobgp-bgpnodestatus-crd.yaml; do
	  if ! diff -u deployments/components/gobgp/$$f $$TMP/$$f > $$TMP/$$f.diff; then
	    echo "ERROR: deployments/components/gobgp/$$f does not match k8gobgp ${GOBGP_TAG}:" >&2
	    head -40 $$TMP/$$f.diff >&2
	    echo "Run 'make fetch-gobgp-crd' and commit the result." >&2
	    exit 1
	  fi
	done
	echo "OK: bundled CRDs and pins match k8gobgp ${GOBGP_TAG}"

.PHONY: helm
helm: CACHE_RULES != mktemp
helm:  ## Package PureLB using Helm
	rm -rf build/build
	mkdir -p build/build
	cp -r build/helm/purelb build/build/
	cp deployments/crds/purelb.io_*.yaml build/build/purelb/crds
	cp deployments/components/gobgp/gobgp-bgpconfig-crd.yaml build/build/purelb/crds/bgp.purelb.io_bgpconfigurations.yaml
	cp deployments/components/gobgp/gobgp-bgpnodestatus-crd.yaml build/build/purelb/crds/bgp.purelb.io_bgpnodestatuses.yaml
	cp README.md build/build/purelb
	mkdir -p build/build/purelb/dashboards
	cp monitoring/dashboard.json build/build/purelb/dashboards/load-balancing.json
	cp monitoring/egress-dashboard.json build/build/purelb/dashboards/egress.json

# Inject ClusterRole rules from the kustomize sources into the Helm
# templates. Each source file is the single source of truth for one role
# (HELM_RBAC_SOURCES). awk extracts lines between "rules:" and the next
# "---" (exclusive on both); sed replaces the marker line with them.
	for t in ${HELM_RBAC_SOURCES}; do
	  tpl=$${t%%:*}; rest=$${t#*:}; marker=$${rest%%:*}; src=$${rest#*:}
	  awk '/^rules:$$/{f=1; next} /^---$$/{f=0} f' $$src > ${CACHE_RULES}
	  sed -i "/@@$${marker}@@/r ${CACHE_RULES}" build/build/purelb/templates/$$tpl
	  sed -i "/@@$${marker}@@/d" build/build/purelb/templates/$$tpl
	done

	sed \
	--expression="s~DEFAULT_REPO~${REGISTRY_IMAGE}~" \
	--expression="s~DEFAULT_TAG~${SUFFIX}~" \
	build/helm/purelb/values.yaml > build/build/purelb/values.yaml

	${HELM} package \
	--version "${SUFFIX}" --app-version "${SUFFIX}" \
	build/build/purelb

.PHONY: scan
scan: ## Scan for vulnerabilities using govulncheck
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

.PHONY: website
website: ## Generate documentation website
	${HUGO} --source website
