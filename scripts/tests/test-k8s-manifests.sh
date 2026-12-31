#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
CHART_DIR="$ROOT_DIR/charts/agent-compose"

fail() {
  printf 'test-k8s-manifests: %s\n' "$*" >&2
  exit 1
}

assert_contains() {
  local file=$1
  local pattern=$2
  grep -Fq -- "$pattern" "$file" || fail "$file does not contain: $pattern"
}

assert_not_contains() {
  local file=$1
  local pattern=$2
  if grep -Fq -- "$pattern" "$file"; then
    fail "$file must not contain: $pattern"
  fi
}

for file in \
  Chart.yaml values.yaml values.schema.json README.md \
  templates/_helpers.tpl templates/serviceaccount.yaml \
  templates/clusterrole.yaml templates/clusterrolebinding.yaml \
  templates/networkpolicy-rbac.yaml \
  templates/pvc.yaml templates/service.yaml templates/deployment.yaml \
  templates/NOTES.txt; do
  [[ -f "$CHART_DIR/$file" ]] || fail "missing charts/agent-compose/$file"
done

assert_contains "$CHART_DIR/Chart.yaml" 'apiVersion: v2'
assert_contains "$CHART_DIR/Chart.yaml" 'name: agent-compose'
assert_contains "$CHART_DIR/values.yaml" 'sandboxNamespace: ""'
assert_contains "$CHART_DIR/templates/_helpers.tpl" '.Release.Namespace'
assert_contains "$CHART_DIR/templates/clusterrolebinding.yaml" 'namespace: {{ .Release.Namespace }}'
assert_contains "$CHART_DIR/templates/pvc.yaml" 'helm.sh/resource-policy: keep'
assert_contains "$CHART_DIR/README.md" '--kube-context prod-cluster'
assert_contains "$CHART_DIR/templates/deployment.yaml" 'name: DEPLOYMENT_MODE'
assert_contains "$CHART_DIR/templates/deployment.yaml" 'value: "k8s"'
assert_not_contains "$CHART_DIR/templates/deployment.yaml" 'RUNTIME_DRIVER'
assert_not_contains "$CHART_DIR/values.yaml" 'driver:'
assert_not_contains "$CHART_DIR/values.schema.json" '"driver"'
assert_contains "$CHART_DIR/values.schema.json" '"additionalProperties": false'
assert_not_contains "$CHART_DIR/templates/NOTES.txt" 'driver.k8s.namespace'
assert_contains "$CHART_DIR/templates/NOTES.txt" 'runtime.sandboxNamespace'
assert_contains "$CHART_DIR/templates/NOTES.txt" 'DEPLOYMENT_MODE=k8s'
assert_contains "$CHART_DIR/README.md" 'DEPLOYMENT_MODE=k8s'
assert_contains "$CHART_DIR/README.md" 'runtime.driver'

if grep -R -n -E 'hostPath:|privileged:|/dev/kvm' "$CHART_DIR/templates" >/dev/null; then
  fail 'in-cluster daemon chart templates must not add sandbox hostPath, privilege, or KVM requirements'
fi

assert_env() {
  local name=$1 value=$2
  awk -v name="$name" -v value="$value" '
    $1 == "-" && $2 == "name:" && $3 == name {
      count++
      getline
      if ($1 == "value:" && ($2 == "\"" value "\"" || (value != "" && $2 == value))) matched++
    }
    END { exit !(count == 1 && matched == 1) }
  ' "$rendered" || fail "expected one explicit $name=$value"
}

if command -v helm >/dev/null 2>&1; then
  rendered=$(mktemp)
  trap 'rm -f "$rendered"' EXIT
  helm lint "$CHART_DIR" >/dev/null \
    || fail 'helm lint rejected charts/agent-compose'
  helm template agent-compose "$CHART_DIR" --namespace team-a >"$rendered" \
    || fail 'helm template rejected charts/agent-compose'
  assert_contains "$rendered" 'value: "team-a"'
  assert_contains "$rendered" 'namespace: team-a'
  assert_env DEPLOYMENT_MODE k8s
  if grep -Fq 'name: RUNTIME_DRIVER' "$rendered"; then
    fail 'the Kubernetes deployment must not set RUNTIME_DRIVER'
  fi
  assert_env AGENT_COMPOSE_RUNTIME_LISTEN_ADDR ''
  assert_env AGENT_COMPOSE_RUNTIME_BASE_URL 'http://agent-compose.team-a.svc.cluster.local:7410'
  if grep -Eq 'name: runtime$|targetPort: runtime$|resources: \["networkpolicies"\]' "$rendered"; then
    fail 'the default chart must not add a workload port or NetworkPolicy permissions'
  fi

  # Explicit env entries take precedence over values imported from a local .env Secret.
  secret='extraEnvFrom[0].secretRef.name=agent-compose-env'
  helm template agent-compose "$CHART_DIR" --namespace team-a --set "$secret" >"$rendered"
  assert_contains "$rendered" 'name: agent-compose-env'
  assert_env AGENT_COMPOSE_RUNTIME_LISTEN_ADDR ''
  assert_env AGENT_COMPOSE_RUNTIME_BASE_URL 'http://agent-compose.team-a.svc.cluster.local:7410'
  assert_env K8S_RUNTIME_BASE_URL 'http://agent-compose.team-a.svc.cluster.local:7410'

  helm template agent-compose "$CHART_DIR" --namespace team-a --set "$secret" \
    --set runtime.listenerPort=7412 --set runtime.sandboxNamespace=guests >"$rendered"
  assert_env HTTP_LISTEN '0.0.0.0:7410'
  assert_env AGENT_COMPOSE_RUNTIME_LISTEN_ADDR '0.0.0.0:7412'
  assert_env AGENT_COMPOSE_RUNTIME_BASE_URL 'http://agent-compose.team-a.svc.cluster.local:7412'
  assert_env K8S_RUNTIME_BASE_URL 'http://agent-compose.team-a.svc.cluster.local:7412'
  assert_contains "$rendered" 'containerPort: 7410'
  assert_contains "$rendered" 'containerPort: 7412'
  assert_contains "$rendered" 'port: 7412'
  assert_contains "$rendered" 'targetPort: runtime'
  assert_contains "$rendered" 'targetPort: http'
  [[ $(grep -c 'port: http$' "$rendered") == 3 ]] || fail 'all probes must stay on the management port'
  assert_contains "$rendered" 'namespace: guests'
  assert_contains "$rendered" 'resources: ["networkpolicies"]'
  helm template agent-compose "$CHART_DIR" --set runtime.listenerPort=7412 --set rbac.create=false \
    --set runtime.runtimeBaseURL=http://engine.example:7412 \
    --set 'extraEnv[0].name=K8S_RUNTIME_BASE_URL' --set 'extraEnv[0].value=http://pods.example:7412' >"$rendered"
  assert_env AGENT_COMPOSE_RUNTIME_BASE_URL 'http://engine.example:7412'
  assert_env K8S_RUNTIME_BASE_URL 'http://pods.example:7412'
  if grep -Fq 'resources: ["networkpolicies"]' "$rendered"; then
    fail 'rbac.create=false must not grant NetworkPolicy permissions'
  fi
  for managed in DEPLOYMENT_MODE K8S_NAMESPACE DATA_ROOT HTTP_LISTEN AGENT_COMPOSE_RUNTIME_LISTEN_ADDR AGENT_COMPOSE_RUNTIME_BASE_URL DEFAULT_IMAGE; do
    if helm template agent-compose "$CHART_DIR" --namespace team-a \
      --set "extraEnv[0].name=$managed" --set 'extraEnv[0].value=override' >/dev/null 2>&1; then
      fail "extraEnv must not override the chart-managed $managed"
    fi
  done
  if helm template agent-compose "$CHART_DIR" --set runtime.listenerPort=7410 >/dev/null 2>&1; then
    fail 'workload and management ports must differ'
  fi
  if helm template agent-compose "$CHART_DIR" --set runtime.driver=k8s >/dev/null 2>&1; then
    fail 'runtime.driver must be rejected now that the chart always uses Kubernetes deployment mode'
  fi
fi

printf 'Kubernetes deployment manifests passed\n'
