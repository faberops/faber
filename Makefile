SHELL := /usr/bin/env bash
.SHELLFLAGS := -euo pipefail -c

BIN_DIR := bin
BINARY := $(BIN_DIR)/faber-controller
CMD_PKG := ./cmd/faber-controller
FABERCTL_BINARY := $(BIN_DIR)/faberctl
FABERCTL_PKG := ./cmd/faberctl
STANDALONE_BINARY := $(BIN_DIR)/faber-standalone
STANDALONE_PKG := ./cmd/faber-standalone

CONTROLLER_GEN_VERSION := v0.23.0
GOLANGCI_LINT_VERSION := v2.15.0
HELM_VERSION := v3.17.3

GO ?= go
CONTROLLER_GEN ?= $(GO) run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)
GOLANGCI_LINT ?= golangci-lint
PNPM ?= pnpm
HELM ?= helm
UI_WEB_DIR := ui
API_DOC_OUT ?= docs/reference/api.md
CLI_DOC_OUT ?= docs/reference/cli.md

.PHONY: all ui-typecheck ui-build build build-faberctl build-standalone build-linux-arm64 build-linux-amd64 generate manifests sync-crds check-crds check-dashboards check-sandbox-schemas check-dockerfile gen-docs sync-version bump-version check-docs helm-check tool-versions eval vet fmt test test-race lint tidy clean

all: generate manifests sync-crds ui-build check-sandbox-schemas check-docs vet test-race eval lint helm-check build build-faberctl build-standalone

ui-typecheck:
	cd $(UI_WEB_DIR) && $(PNPM) run typecheck

ui-build:
	cd $(UI_WEB_DIR) && $(PNPM) install --frozen-lockfile && $(PNPM) run build

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BINARY) $(CMD_PKG)

build-faberctl:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -o $(FABERCTL_BINARY) $(FABERCTL_PKG)

build-standalone:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -o $(STANDALONE_BINARY) $(STANDALONE_PKG)

build-linux-arm64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -o $(BINARY)-linux-arm64 $(CMD_PKG)

build-linux-amd64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -o $(BINARY)-linux-amd64 $(CMD_PKG)

generate:
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

manifests:
	$(CONTROLLER_GEN) crd rbac:roleName=faber-manager-role paths="./api/..." output:crd:artifacts:config=config/crd/bases

sync-crds:
	cp config/crd/bases/*.yaml charts/faber/crds/

check-crds:
	diff -ru config/crd/bases charts/faber/crds
	@dir="$$(mktemp -d)"; trap 'rm -rf -- "$$dir"' EXIT; \
	$(CONTROLLER_GEN) crd paths="./api/..." output:crd:artifacts:config="$$dir"; \
	diff -ru config/crd/bases "$$dir"

check-dashboards:
	diff -u deploy/dashboards/faber.json charts/faber/dashboards/faber.json
	jq empty deploy/dashboards/faber.json charts/faber/dashboards/faber.json

check-sandbox-schemas:
	./scripts/check-sandbox-schemas.sh

check-dockerfile:
	GO="$(GO)" ./scripts/check-dockerfile-context.sh

DOCGEN_SYNC_VERSION ?= true

gen-docs:
	$(GO) run ./cmd/faber-docgen generate --crd-dir config/crd/bases --api-out $(API_DOC_OUT) --cli-out $(CLI_DOC_OUT) --repo-root . --sync-version=$(DOCGEN_SYNC_VERSION)

sync-version:
	$(GO) run ./cmd/faber-docgen sync-version --repo-root .

bump-version:
	@test -n "$(VERSION)" || (echo "Usage: make bump-version VERSION=X.Y.Z" >&2; exit 2)
	$(GO) run ./cmd/faber-docgen bump-version --repo-root . --version "$(VERSION)"
	$(MAKE) gen-docs
	$(MAKE) check-docs

check-docs:
	./scripts/check-docs.sh

tool-versions:
	@printf '%s\n' 'controller-gen=$(CONTROLLER_GEN_VERSION)' 'golangci-lint=$(GOLANGCI_LINT_VERSION)' 'helm=$(HELM_VERSION)'

helm-check: check-dashboards
	@test "$$($(HELM) version --template '{{.Version}}')" = '$(HELM_VERSION)' || { echo 'Helm $(HELM_VERSION) is required' >&2; exit 1; }
	$(HELM) lint charts/faber --strict
	$(HELM) lint charts/faber --strict --set agentSandbox.enabled=true --set sandbox.enabled=true
	$(HELM) lint charts/faber --strict --set sandbox.enabled=true --set sandbox.variants.security.enabled=true --set sandbox.variants.iac.enabled=true --set sandbox.variants.gitops.enabled=true
	$(HELM) lint charts/faber --strict --set webhook.separatePort=true --set webhook.httpRoute.enabled=true
	$(HELM) lint charts/faber --strict --set acl.validatingAdmissionPolicy.enabled=true
	$(HELM) lint charts/faber --strict --set auth.trustedProxy.userHeader=Remote-User --set auth.trustedProxy.groupsHeader=Remote-Groups
	$(HELM) lint charts/faber --strict --set fleet.role=hub --set fleet.tokenExistingSecret=faber-fleet
	$(HELM) lint charts/faber --strict --set fleet.role=spoke --set fleet.tokenExistingSecret=faber-fleet --set fleet.hubUrl=https://hub.faber.example.com --set fleet.clusterId=eu-west-1
	$(HELM) lint charts/faber --strict --set memory.enabled=true
	@set -e; \
		for public_url in '' https://faber.example.com https://proba.ops.example; do \
			out="$$($(HELM) template faber charts/faber --namespace faber --set prometheusRule.enabled=true \
				--set-string controller.publicUrl="$$public_url" -s templates/prometheusrule.yaml)"; \
			if [[ "$$public_url" == https://proba.ops.example ]]; then \
				test "$$(grep -cF "$$public_url" <<< "$$out")" -eq 6; \
			else \
				test "$$(grep -cF 'in Proba.' <<< "$$out")" -eq 5; \
				if grep -Fq -e 'at .' -e 'and .' -e 'faber.example.com' <<< "$$out"; then exit 1; fi; \
			fi; \
		done
	@out="$$($(HELM) template faber charts/faber --namespace faber --include-crds)"; \
	! grep -Fq 'name: sandboxes.agents.x-k8s.io' <<< "$$out"; \
	! grep -Fq 'name: sandboxclaims.extensions.agents.x-k8s.io' <<< "$$out"; \
	! grep -Fq 'name: sandboxtemplates.extensions.agents.x-k8s.io' <<< "$$out"; \
	! grep -Fq 'name: sandboxwarmpools.extensions.agents.x-k8s.io' <<< "$$out"; \
	! grep -Fq 'name: agent-sandbox-controller' <<< "$$out"; \
	! grep -Fq -- '--ui-enabled' <<< "$$out"; \
	! grep -Fq -- '--ui-read-only' <<< "$$out"; \
	! grep -Fq -- '--learning' <<< "$$out"; \
	! grep -Fq -- '--memory-enabled' <<< "$$out"; \
	! grep -Fq -- '--trusted-proxy-user-header' <<< "$$out"; \
	! grep -Fq -- '--trusted-proxy-groups-header' <<< "$$out"; \
	! grep -Fq -- '--fleet-role' <<< "$$out"; \
	! grep -Fq -- '--fleet-hub-url' <<< "$$out"; \
	! grep -Fq -- '--fleet-cluster-id' <<< "$$out"; \
	! grep -Fq -- '--fleet-display-name' <<< "$$out"; \
	! grep -Fq -- '--fleet-region' <<< "$$out"; \
	! grep -Fq -- '--fleet-sync-interval' <<< "$$out"; \
	! grep -Fq 'FABER_FLEET_TOKEN' <<< "$$out"; \
	! grep -Fq 'kind: ValidatingAdmissionPolicy' <<< "$$out"; \
	! grep -Fq 'kind: ValidatingAdmissionPolicyBinding' <<< "$$out"; \
	! grep -Fq 'name: faber-validator-security' <<< "$$out"; \
	! grep -Fq 'name: faber-validator-iac' <<< "$$out"; \
	! grep -Fq 'name: faber-webhooks' <<< "$$out"; \
	! grep -Fq -- '--webhook-bind-address=' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber --include-crds \
		--set agentSandbox.enabled=true \
		--set sandbox.enabled=true)"; \
	grep -Fq 'name: sandboxes.agents.x-k8s.io' <<< "$$out"; \
	grep -Fq 'name: sandboxclaims.extensions.agents.x-k8s.io' <<< "$$out"; \
	grep -Fq 'name: sandboxtemplates.extensions.agents.x-k8s.io' <<< "$$out"; \
	grep -Fq 'name: sandboxwarmpools.extensions.agents.x-k8s.io' <<< "$$out"; \
	grep -Fq 'name: agent-sandbox-controller' <<< "$$out"; \
	grep -Fq -- '--extensions=true' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set agentSandbox.enabled=true \
		--set sandbox.enabled=true \
		-s templates/sandbox.yaml)"; \
	grep -Fq 'kind: SandboxTemplate' <<< "$$out"; \
	! grep -Fq 'runtimeClassName:' <<< "$$out"; \
	! grep -Fq 'name: faber-validator-security' <<< "$$out"; \
	! grep -Fq 'name: faber-validator-iac' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set sandbox.enabled=false \
		--set sandbox.variants.security.enabled=true \
		--set sandbox.variants.iac.enabled=true)"; \
	! grep -Fq 'kind: SandboxTemplate' <<< "$$out"; \
	! grep -Fq 'kind: SandboxWarmPool' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set sandbox.enabled=true \
		--set sandbox.runtimeClassName=gvisor \
		--set sandbox.variants.security.enabled=true \
		--set sandbox.variants.iac.enabled=true \
		--set sandbox.variants.gitops.enabled=true \
		-s templates/sandbox.yaml)"; \
	sec_tpl="$$(awk 'BEGIN{RS="---"} /kind: SandboxTemplate\n/ && /name: faber-validator-security\n/' <<< "$$out")"; \
	sec_pool="$$(awk 'BEGIN{RS="---"} /kind: SandboxWarmPool\n/ && /name: faber-validator-security\n/' <<< "$$out")"; \
	iac_tpl="$$(awk 'BEGIN{RS="---"} /kind: SandboxTemplate\n/ && /name: faber-validator-iac\n/' <<< "$$out")"; \
	iac_pool="$$(awk 'BEGIN{RS="---"} /kind: SandboxWarmPool\n/ && /name: faber-validator-iac\n/' <<< "$$out")"; \
	gitops_tpl="$$(awk 'BEGIN{RS="---"} /kind: SandboxTemplate\n/ && /name: faber-validator-gitops\n/' <<< "$$out")"; \
	gitops_pool="$$(awk 'BEGIN{RS="---"} /kind: SandboxWarmPool\n/ && /name: faber-validator-gitops\n/' <<< "$$out")"; \
	grep -Fq 'name: faber-validator-security' <<< "$$sec_tpl"; \
	grep -Fq 'ghcr.io/faberops/faber-sandbox-security:' <<< "$$sec_tpl"; \
	grep -Fq 'automountServiceAccountToken: false' <<< "$$sec_tpl"; \
	grep -Fq 'egress: []' <<< "$$sec_tpl"; \
	grep -Fq 'runAsUser: 65532' <<< "$$sec_tpl"; \
	grep -Fq 'readOnlyRootFilesystem: true' <<< "$$sec_tpl"; \
	grep -Fq 'runtimeClassName: gvisor' <<< "$$sec_tpl"; \
	grep -Fq 'name: faber-validator-security' <<< "$$sec_pool"; \
	grep -Fq 'replicas: 0' <<< "$$sec_pool"; \
	grep -Fq 'name: faber-validator-iac' <<< "$$iac_tpl"; \
	grep -Fq 'ghcr.io/faberops/faber-sandbox-iac:' <<< "$$iac_tpl"; \
	grep -Fq 'automountServiceAccountToken: false' <<< "$$iac_tpl"; \
	grep -Fq 'egress: []' <<< "$$iac_tpl"; \
	grep -Fq 'runAsUser: 65532' <<< "$$iac_tpl"; \
	grep -Fq 'readOnlyRootFilesystem: true' <<< "$$iac_tpl"; \
	grep -Fq 'runtimeClassName: gvisor' <<< "$$iac_tpl"; \
	grep -Fq 'name: faber-validator-iac' <<< "$$iac_pool"; \
	grep -Fq 'replicas: 0' <<< "$$iac_pool"; \
	grep -Fq 'name: faber-validator-gitops' <<< "$$gitops_tpl"; \
	grep -Fq 'ghcr.io/faberops/faber-sandbox-gitops:' <<< "$$gitops_tpl"; \
	grep -Fq 'automountServiceAccountToken: false' <<< "$$gitops_tpl"; \
	grep -Fq 'egress: []' <<< "$$gitops_tpl"; \
	grep -Fq 'runAsUser: 65532' <<< "$$gitops_tpl"; \
	grep -Fq 'readOnlyRootFilesystem: true' <<< "$$gitops_tpl"; \
	grep -Fq 'runtimeClassName: gvisor' <<< "$$gitops_tpl"; \
	grep -Fq 'name: faber-validator-gitops' <<< "$$gitops_pool"; \
	grep -Fq 'replicas: 0' <<< "$$gitops_pool"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set agentSandbox.enabled=true \
		--set sandbox.enabled=true \
		--set sandbox.runtimeClassName=gvisor \
		-s templates/sandbox.yaml)"; \
	grep -Fq 'kind: SandboxTemplate' <<< "$$out"; \
	grep -Fq 'runtimeClassName: gvisor' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set rbac.namespaced=true)"; \
	! grep -Fq 'kind: ClusterRole' <<< "$$out"; \
	! grep -Fq 'kind: ClusterRoleBinding' <<< "$$out"; \
	grep -Fq 'kind: Role' <<< "$$out"; \
	grep -Fq 'faberops.dev' <<< "$$out"; \
	grep -Fq -- '--watch-namespace=faber' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set 'controller.watchNamespaces={team-a,team-b}')"; \
	grep -Fq -- '--watch-namespace=team-a,team-b' <<< "$$out"
	@if $(HELM) template faber charts/faber --namespace faber \
		--set rbac.namespaced=true \
		--set auth.mode=k8s >/dev/null 2>&1; then \
		echo "FAIL: rbac.namespaced=true with auth.mode=k8s must fail rendering" >&2; \
		exit 1; \
	fi
	$(HELM) template faber charts/faber --namespace faber \
		--set replicaCount=2 \
		--set store.driver=postgres \
		--set store.postgres.existingSecret=faber-postgres \
		--set rbac.argocdReadOnly=true \
		--set serviceMonitor.enabled=true \
		--set prometheusRule.enabled=true \
		--set prometheusRule.additionalLabels.release=kube-prometheus-stack \
		--set httpRoute.enabled=true \
		--set sandbox.enabled=true > /dev/null
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set grafanaDashboard.enabled=true)"; \
	grep -Fq 'kind: ConfigMap' <<< "$$out"; \
	grep -Fq 'name: faber-dashboard' <<< "$$out"; \
	grep -Fq 'grafana_dashboard: "1"' <<< "$$out"; \
	! grep -Fq 'kind: GrafanaDashboard' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set grafanaDashboard.enabled=true \
		--set grafanaDashboard.sidecar.enabled=false \
		--set grafanaDashboard.grafanaOperator.enabled=true)"; \
	grep -Fq 'kind: ConfigMap' <<< "$$out"; \
	grep -Fq 'name: faber-dashboard' <<< "$$out"; \
	grep -Fq 'kind: GrafanaDashboard' <<< "$$out"; \
	! grep -Fq 'grafana_dashboard: "1"' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set ui.enabled=false \
		--set ui.readOnly=true \
		-s templates/deployment.yaml)"; \
	grep -Fq -- '--ui-enabled=false' <<< "$$out"; \
	grep -Fq -- '--ui-read-only=true' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set webhook.separatePort=true \
		--set webhook.httpRoute.enabled=true \
		--set 'webhook.ingressFrom[0].namespaceSelector.matchLabels.role=gateway')"; \
	grep -Fq -- '--webhook-bind-address=:8082' <<< "$$out"; \
	grep -Fq 'name: webhook' <<< "$$out"; \
	grep -Fq 'containerPort: 8082' <<< "$$out"; \
	grep -Fq 'name: faber-webhooks' <<< "$$out"; \
	grep -Fq 'kind: HTTPRoute' <<< "$$out"; \
	grep -Fq 'role: gateway' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set webhook.separatePort=true \
		-s templates/webhook-service.yaml)"; \
	grep -Fq 'kind: Service' <<< "$$out"; \
	grep -Fq 'name: faber-webhooks' <<< "$$out"; \
	grep -Fq 'port: 8082' <<< "$$out"; \
	grep -Fq 'targetPort: webhook' <<< "$$out"; \
	! grep -Fq 'targetPort: http' <<< "$$out"; \
	! grep -Fq 'targetPort: metrics' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set webhook.separatePort=true \
		--set webhook.httpRoute.enabled=true \
		-s templates/webhook-httproute.yaml)"; \
	grep -Fq 'kind: HTTPRoute' <<< "$$out"; \
	grep -Fq 'name: faber-webhooks' <<< "$$out"; \
	grep -Fq 'hooks.faber.example.com' <<< "$$out"; \
	grep -Fq 'value: /webhooks' <<< "$$out"; \
	grep -Fq 'port: 8082' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set webhook.separatePort=false \
		--set webhook.httpRoute.enabled=true)"; \
	! grep -Fq 'name: faber-webhooks' <<< "$$out"; \
	! grep -Fq 'kind: HTTPRoute' <<< "$$out"; \
	! grep -Fq -- '--webhook-bind-address=' <<< "$$out"
	@if $(HELM) template faber charts/faber --namespace faber \
		--set webhook.separatePort=true \
		--set webhook.port=8080 >/dev/null 2>&1; then \
		echo "FAIL: webhook.separatePort=true with colliding webhook.port must fail rendering" >&2; \
		exit 1; \
	fi
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set 'rbac.writeRules[0].apiGroups[0]=apps' \
		--set 'rbac.writeRules[0].resources[0]=deployments' \
		--set 'rbac.writeRules[0].verbs[0]=patch' \
		-s templates/rbac.yaml)"; \
	role_out="$$(awk 'BEGIN{RS="---"} /kind: Role\n/' <<< "$$out")"; \
	cluster_role_out="$$(awk 'BEGIN{RS="---"} /kind: ClusterRole\n/' <<< "$$out")"; \
	grep -Fq 'kind: Role' <<< "$$role_out"; \
	! grep -Fq 'deployments' <<< "$$role_out"; \
	grep -Fq 'kind: ClusterRole' <<< "$$cluster_role_out"; \
	grep -Fq 'deployments' <<< "$$cluster_role_out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set rbac.namespaced=true \
		--set 'rbac.writeRules[0].apiGroups[0]=apps' \
		--set 'rbac.writeRules[0].resources[0]=deployments' \
		--set 'rbac.writeRules[0].verbs[0]=patch' \
		-s templates/rbac.yaml)"; \
	! grep -Fq 'kind: ClusterRole' <<< "$$out"; \
	grep -Fq 'kind: Role' <<< "$$out"; \
	grep -Fq 'deployments' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		-s templates/rbac.yaml)"; \
	cluster_role_out="$$(awk 'BEGIN{RS="---"} /kind: ClusterRole\n/' <<< "$$out")"; \
	grep -Fq -- '- targetclusters' <<< "$$cluster_role_out"; \
	grep -Fq -- '- targetclusters/status' <<< "$$cluster_role_out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set rbac.namespaced=true \
		-s templates/rbac.yaml)"; \
	role_out="$$(awk 'BEGIN{RS="---"} /kind: Role\n/' <<< "$$out")"; \
	! grep -Fq 'kind: ClusterRole' <<< "$$out"; \
	grep -Fq -- '- targetclusters' <<< "$$role_out"; \
	grep -Fq -- '- targetclusters/status' <<< "$$role_out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set acl.validatingAdmissionPolicy.enabled=true \
		-s templates/validatingadmissionpolicy.yaml)"; \
	vap_out="$$(awk 'BEGIN{RS="---"} /kind: ValidatingAdmissionPolicy\n/' <<< "$$out")"; \
	vapb_out="$$(awk 'BEGIN{RS="---"} /kind: ValidatingAdmissionPolicyBinding\n/' <<< "$$out")"; \
	grep -Fq 'apiVersion: admissionregistration.k8s.io/v1' <<< "$$vap_out"; \
	grep -Fq 'kind: ValidatingAdmissionPolicy' <<< "$$vap_out"; \
	grep -Fq 'v1beta1' <<< "$$vap_out"; \
	grep -Fq 'automationruns' <<< "$$vap_out"; \
	grep -Fq 'UPDATE' <<< "$$vap_out"; \
	grep -Fq 'request.userInfo.username' <<< "$$vap_out"; \
	grep -Fq 'system:serviceaccount:faber:faber' <<< "$$vap_out"; \
	grep -Fq 'faberops.dev/approval-decision' <<< "$$vap_out"; \
	grep -Fq 'faberops.dev/approval-actor' <<< "$$vap_out"; \
	grep -Fq 'apiVersion: admissionregistration.k8s.io/v1' <<< "$$vapb_out"; \
	grep -Fq 'kind: ValidatingAdmissionPolicyBinding' <<< "$$vapb_out"; \
	grep -Fq -- '- Deny' <<< "$$vapb_out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set acl.validatingAdmissionPolicy.enabled=true \
		--set acl.validatingAdmissionPolicy.controllerServiceAccount=system:serviceaccount:ops:custom-faber \
		-s templates/validatingadmissionpolicy.yaml)"; \
	grep -Fq 'system:serviceaccount:ops:custom-faber' <<< "$$out"; \
	! grep -Fq 'system:serviceaccount:faber:faber' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set auth.trustedProxy.userHeader=Remote-User \
		-s templates/deployment.yaml)"; \
	grep -Fq -- '--trusted-proxy-user-header=Remote-User' <<< "$$out"; \
	! grep -Fq -- '--trusted-proxy-groups-header' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set auth.trustedProxy.userHeader=Remote-User \
		--set auth.trustedProxy.groupsHeader=Remote-Groups \
		-s templates/deployment.yaml)"; \
	grep -Fq -- '--trusted-proxy-user-header=Remote-User' <<< "$$out"; \
	grep -Fq -- '--trusted-proxy-groups-header=Remote-Groups' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set fleet.role=hub \
		--set fleet.tokenExistingSecret=faber-fleet \
		-s templates/deployment.yaml)"; \
	grep -Fq -- '--fleet-role=hub' <<< "$$out"; \
	grep -Fq 'name: FABER_FLEET_TOKEN' <<< "$$out"; \
	grep -Fq 'name: faber-fleet' <<< "$$out"; \
	grep -Fq 'key: token' <<< "$$out"; \
	! grep -Fq -- '--fleet-hub-url' <<< "$$out"; \
	! grep -Fq -- '--fleet-cluster-id' <<< "$$out"; \
	! grep -Fq -- '--fleet-display-name' <<< "$$out"; \
	! grep -Fq -- '--fleet-region' <<< "$$out"; \
	! grep -Fq -- '--fleet-sync-interval' <<< "$$out"
	@out="$$($(HELM) template faber charts/faber --namespace faber \
		--set fleet.role=spoke \
		--set fleet.tokenExistingSecret=faber-fleet \
		--set fleet.tokenSecretKey=fleet-token \
		--set fleet.hubUrl=https://hub.faber.example.com \
		--set fleet.clusterId=eu-west-1 \
		--set 'fleet.displayName=EU West' \
		--set fleet.region=eu-west \
		--set fleet.syncInterval=30s \
		-s templates/deployment.yaml)"; \
	grep -Fq -- '--fleet-role=spoke' <<< "$$out"; \
	grep -Fq -- '--fleet-hub-url=https://hub.faber.example.com' <<< "$$out"; \
	grep -Fq -- '--fleet-cluster-id=eu-west-1' <<< "$$out"; \
	grep -Fq -- '--fleet-display-name=EU West' <<< "$$out"; \
	grep -Fq -- '--fleet-region=eu-west' <<< "$$out"; \
	grep -Fq -- '--fleet-sync-interval=30s' <<< "$$out"; \
	grep -Fq 'name: FABER_FLEET_TOKEN' <<< "$$out"; \
	grep -Fq 'name: faber-fleet' <<< "$$out"; \
	grep -Fq 'key: fleet-token' <<< "$$out"
	@if $(HELM) template faber charts/faber --namespace faber \
		--set fleet.role=hub >/dev/null 2>&1; then \
		echo "FAIL: fleet.role=hub without fleet.tokenExistingSecret must fail rendering" >&2; \
		exit 1; \
	fi
	@if $(HELM) template faber charts/faber --namespace faber \
		--set fleet.role=spoke \
		--set fleet.hubUrl=https://hub.faber.example.com \
		--set fleet.clusterId=eu-west-1 >/dev/null 2>&1; then \
		echo "FAIL: fleet.role=spoke without fleet.tokenExistingSecret must fail rendering" >&2; \
		exit 1; \
	fi
	@if $(HELM) template faber charts/faber --namespace faber \
		--set fleet.role=spoke \
		--set fleet.tokenExistingSecret=faber-fleet \
		--set fleet.clusterId=eu-west-1 >/dev/null 2>&1; then \
		echo "FAIL: fleet.role=spoke without fleet.hubUrl must fail rendering" >&2; \
		exit 1; \
	fi
	@if $(HELM) template faber charts/faber --namespace faber \
		--set fleet.role=spoke \
		--set fleet.tokenExistingSecret=faber-fleet \
		--set fleet.hubUrl=https://hub.faber.example.com >/dev/null 2>&1; then \
		echo "FAIL: fleet.role=spoke without fleet.clusterId must fail rendering" >&2; \
		exit 1; \
	fi

eval:
	$(GO) run ./cmd/faber-eval --fixtures test/eval/fixtures

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet ./...

test:
	$(GO) test ./...

test-race:
	$(GO) test -race -count=1 ./...

lint:
	@test "v$$($(GOLANGCI_LINT) version --short)" = '$(GOLANGCI_LINT_VERSION)' || { echo 'golangci-lint $(GOLANGCI_LINT_VERSION) is required' >&2; exit 1; }
	$(GOLANGCI_LINT) run ./...

tidy:
	$(GO) mod tidy

clean:
	rm -rf $(BIN_DIR)
