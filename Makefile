# Linux/macOS shortcuts. On Windows, run the commands in each target directly.
ENVTEST_K8S_VERSION ?= 1.35.0
SETUP_ENVTEST := go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.23

.PHONY: build test unit envtest lint vuln rules demo

build:
	go build -o kubectl-why ./cmd/kubectl-why

## unit: rule tests on the fake clientset, CLI and MCP tests (no binaries needed)
unit:
	go test ./internal/...

## envtest: download kube-apiserver and etcd into ./bin
envtest:
	$(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir ./bin -p path

## test: everything, including the integration suite against a real API server
test: envtest
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir ./bin -i -p path)" go test -count=1 ./...

lint:
	gofmt -l . | (! grep .)
	go vet ./...
	golangci-lint run

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...

rules: build
	./kubectl-why rules

## demo: regenerate docs/demo (README before/after) from the envtest scenarios
demo: envtest
	KUBECTL_WHY_DEMO=1 KUBECTL=$$(which kubectl) KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir ./bin -i -p path)" \
		go test -count=1 ./test/integration -run TestWriteDemo -v
