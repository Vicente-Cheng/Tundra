.PHONY: build
build:
	@mkdir -p bin
	go build -o bin/manager ./cmd

CONTROLLER_GEN ?= $(CURDIR)/bin/controller-gen-v0.18.0

$(CONTROLLER_GEN):
	@mkdir -p $(dir $@)
	GOBIN=$(dir $@) go install sigs.k8s.io/controller-tools/cmd/controller-gen@v0.18.0
	mv $(dir $@)controller-gen $@

.PHONY: generate manifests
generate: $(CONTROLLER_GEN)
	$(CONTROLLER_GEN) object paths=./api/...

manifests: $(CONTROLLER_GEN)
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:artifacts:config=charts/tundra/crds
	$(CONTROLLER_GEN) rbac:roleName=manager-role paths=./internal/controller output:rbac:artifacts:config=charts/tundra/files

ENVTEST ?= $(CURDIR)/bin/setup-envtest
ENVTEST_VERSION := v0.0.0-20261123162629-4fe44a3d3877

$(ENVTEST):
	@mkdir -p $(dir $@)
	GOBIN=$(dir $@) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION)

.PHONY: test
test: $(ENVTEST)
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use 1.33.0 --bin-dir $(CURDIR)/bin -p path)" go test ./...

.PHONY: lint
lint:
	go vet ./...
	./bin/golangci-lint run ./...

.PHONY: test-e2e
test-e2e:
	./ci/e2e.sh
