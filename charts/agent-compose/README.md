# Agent-Compose Helm Chart

This chart installs the Agent-Compose daemon and its Kubernetes runtime
permissions. The daemon is intentionally deployed as one replica. SQLite is
single-writer, and PostgreSQL mode also holds a single-daemon advisory lock;
multi-replica operation is not supported by either backend yet.

## PostgreSQL backend

The chart still deploys one daemon replica. To use an external PostgreSQL
database, pass the settings through `extraEnv` (keep the password in a Secret):

```yaml
extraEnv:
  - name: DB_DRIVER
    value: postgres
  - name: DB_URL
    valueFrom:
      secretKeyRef:
        name: agent-compose-database
        key: url
```

The daemon applies migrations automatically and holds a single-instance
advisory lock. `DATA_ROOT` (the chart's PersistentVolume) is still required for
workspaces, sandboxes, and image caches.

## Install

```bash
helm install agent-compose ./charts/agent-compose \
  --kube-context prod-cluster \
  --namespace team-a \
  --create-namespace
```

The Helm release namespace is used as the default sandbox namespace. The chart
also renders the in-cluster callback URL and the ClusterRoleBinding subject
from that namespace; no `agent-compose` namespace is hard-coded.

## Common values

```bash
helm upgrade --install agent-compose ./charts/agent-compose \
  --kube-context prod-cluster \
  --namespace team-a \
  --create-namespace \
  --set image.repository=registry.example.com/agent-compose \
  --set image.tag=v1.2.3 \
  --set guestImage=registry.example.com/agent-compose-guest:v1.2.3 \
  --set persistence.storageClass=fast-ssd \
  --set persistence.size=20Gi
```

Use `runtime.sandboxNamespace` only when the daemon is intentionally allowed
to create sandbox Pods in a namespace other than the release namespace. The
target namespace must exist and the chart's cluster-scoped RBAC must remain
enabled.

For private registries, create an image pull secret and pass it with
`--set imagePullSecrets[0].name=registry-credentials`.

## Dedicated workload listener

The default `runtime.listenerPort: 0` keeps one HTTP port. To separate the
runtime LLM facade and forward proxy from management, add the following
values or pass `--set runtime.listenerPort=7412`.

```yaml
runtime:
  listenerPort: 7412
```

Choose a different port from `service.port` (7410 by default). This example
leaves 7411 for `CAP_GRPC_LISTEN`. The Pod and Service expose both ports.
Startup, readiness and liveness probes stay on the management port. Keep
that port accessible only to trusted clients. Check both ports before
using a `NodePort` or `LoadBalancer` Service.

By default both runtime URLs use the Service DNS name on the workload port.
Use `runtime.runtimeBaseURL` to change the common address or set
`K8S_RUNTIME_BASE_URL` in `extraEnv` for a Pod-specific address. In split mode
both must be non-loopback HTTP origins on the workload port. Test reachability
from the sandbox namespace and recreate sandboxes retaining the old URL.

For split deployments with `rbac.create`, the chart grants the daemon
`get`, `create` and `update` on NetworkPolicies in the configured sandbox
namespace. Grant those permissions separately for any other namespace
using enforced egress. The driver derives per-sandbox rules from the Pod
callback address. Verify that the CNI enforces NetworkPolicy and that the
guest can resolve and reach the Service on the workload port.

## Daemon default LLM credential

Agents that supply their own credential via `agent-compose.yml` (an agent's
`env:` block, resolved by the `agent-compose` CLI from its own local
environment and sent per-session) need nothing from this chart. This section
is only for the daemon's *fallback* provider - the one it bootstraps from its
own process environment when a session supplies no credential of its own
(`LLM_API_KEY`/`OPENAI_API_KEY`/`LLM_MODEL`/`LLM_API_ENDPOINT`/
`LLM_API_PROTOCOL`/`LLM_MAX_OUTPUT_TOKENS`, all loaded in
`pkg/config/config.go`'s `loadLLMEnvConfig`). Locally this is the same `.env`
file `agent-compose daemon` loads via `godotenv.Load()` on startup
(`cmd/agent-compose/cli_daemon.go`) - `os.Getenv` does not care whether a
variable came from that file or from a Pod's env, so the same `.env` maps
directly onto the daemon's container env.

To import only the intended `LLM_*` settings, put those entries in a local
`.env.llm` file and create a Secret from it.

```bash
kubectl create secret generic agent-compose-env \
  --namespace team-a \
  --from-env-file=.env.llm
```

```yaml
# values.yaml
extraEnvFrom:
  - secretRef:
      name: agent-compose-env
```

`--from-env-file` turns every `KEY=VALUE` line into its own Secret entry, and
`envFrom.secretRef` injects each one as a same-named container env var - the
raw values never pass through `--set`/values files/`helm get values` history,
only the Secret's name does.

If you already import a full Compose `.env` file, Kubernetes gives explicit
`env` entries precedence over `envFrom`. The chart always sets `HTTP_LISTEN`,
`AGENT_COMPOSE_RUNTIME_LISTEN_ADDR` (empty by default),
`AGENT_COMPOSE_RUNTIME_BASE_URL` and `K8S_RUNTIME_BASE_URL`. Listener settings
from the Secret cannot enable split mode or redirect Pod callbacks. Other
unmanaged keys are still imported.

For multiple providers or per-model metadata, use `$DATA_ROOT/models.json`
instead (see the [agent-compose.yml manual's "Daemon `models.json`"
section](../../docs/pages/agent-compose-yaml-manual.md#daemon-modelsjson)). The
chart has no dedicated field for it today - with `persistence.enabled: true`
(the default), `$DATA_ROOT` is the daemon's PVC (mounted at `/data`), so
`kubectl cp models.json <pod>:/data/models.json` and a rollout restart works;
there is no ConfigMap/extra-volume mount for it yet.

## Inspect and remove

```bash
helm get manifest agent-compose -n team-a
kubectl -n team-a rollout status deployment/agent-compose
helm uninstall agent-compose -n team-a
```

The chart marks its daemon PVC with `helm.sh/resource-policy: keep`, so
uninstalling the release leaves the PVC available for a later reinstall. Back
up daemon state before deleting the PVC manually.
