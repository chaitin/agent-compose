#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)

# The strict sandbox profile is selected through these variables. Clear any
# inherited values so the default placement assertions are deterministic; the
# strict case below sets them for its own compose invocation.
unset DOCKER_SANDBOX_NETWORK DOCKER_SANDBOX_NETWORK_STRICT
unset AGENT_COMPOSE_RUNTIME_LISTEN_ADDR AGENT_COMPOSE_RUNTIME_BASE_URL

if ! command -v docker >/dev/null 2>&1 || ! docker compose version >/dev/null 2>&1; then
  printf 'Docker Compose is required to validate deployment configuration\n' >&2
  exit 1
fi
if ! command -v jq >/dev/null 2>&1; then
  printf 'jq is required to validate rendered Compose configuration\n' >&2
  exit 1
fi

compose_config() {
  env \
    -u COMPOSE_FILE \
    -u COMPOSE_PROFILES \
    -u AGENT_COMPOSE_IMAGE \
    -u AGENT_COMPOSE_SANDBOX_HOST_IMAGE \
    -u AGENT_COMPOSE_FRONTEND_IMAGE \
    -u AGENT_COMPOSE_DATA_DIR \
    -u AGENT_COMPOSE_UI_DATA_DIR \
    docker compose \
      --project-directory "$ROOT_DIR" \
      --env-file "$ROOT_DIR/.env.example" \
      "$@" \
      config --format json
}

base_json=$(compose_config -f "$ROOT_DIR/docker-compose.yml")
# The UI normally reads the operator's .env. Use the same fixture as the daemon.
ui_json=$(compose_config -f "$ROOT_DIR/docker-compose.yml" -f - --profile with-ui <<'YAML'
services:
  agent-compose-ui:
    env_file: !override [.env.example]
YAML
)
kvm_json=$(compose_config -f "$ROOT_DIR/docker-compose.yml" -f "$ROOT_DIR/docker-compose.kvm.yml")
sandbox_json=$(compose_config -f "$ROOT_DIR/docker-compose.yml" -f "$ROOT_DIR/docker-compose.sandbox-network.yml")
local_json=$(compose_config -f "$ROOT_DIR/docker-compose.yml" -f "$ROOT_DIR/docker-compose.override.yml.example")

# Base daemon contract: Docker-only, loopback-published 7410, no privilege.
jq -e --arg data_source "$ROOT_DIR/data" '
  .services["agent-compose"] as $service |
  $service.privileged != true and
  (($service.devices // []) | length == 0) and
  $service.build == null and
  $service.environment.AGENT_COMPOSE_RUNTIME_LISTEN_ADDR == "" and
  $service.environment.AGENT_COMPOSE_RUNTIME_BASE_URL == "http://agent-compose:7410" and
  ($service.ports | length == 1) and
  any($service.volumes[]; .source == "/var/run/docker.sock" and .target == "/var/run/docker.sock") and
  any($service.volumes[]; .source == $data_source and .target == "/data") and
  any($service.volumes[]; .target == "/data/work/.env" and .read_only == true) and
  any($service.ports[]; .host_ip == "127.0.0.1" and .target == 7410 and .published == "7410")
' >/dev/null <<<"$base_json"

jq -e --arg data_source "$ROOT_DIR/data" --arg ui_data_source "$ROOT_DIR/data/agent-compose-ui" '
  .services["agent-compose-ui"] as $service |
  any($service.volumes[]; .source == $ui_data_source and .target == "/data") and
  any($service.volumes[]; .source == ($data_source + "/sandboxes") and .target == "/data/sandboxes" and .read_only == true)
' >/dev/null <<<"$ui_json"

# A second listener is reachable inside Compose without publishing it to
# the host. In KVM mode the namespace holder owns the published ports.
split_config() {
  AGENT_COMPOSE_RUNTIME_LISTEN_ADDR=0.0.0.0:7412 \
    AGENT_COMPOSE_RUNTIME_BASE_URL=http://agent-compose:7412 \
    compose_config -f "$ROOT_DIR/docker-compose.yml" "$@"
}
for owner in agent-compose netns; do
  if [[ $owner == netns ]]; then
    split_json=$(split_config -f "$ROOT_DIR/docker-compose.kvm.yml")
  else
    split_json=$(split_config)
  fi
  jq -e --arg owner "$owner" '
    .services["agent-compose"].environment as $env |
    $env.AGENT_COMPOSE_RUNTIME_LISTEN_ADDR == "0.0.0.0:7412" and
    $env.AGENT_COMPOSE_RUNTIME_BASE_URL == "http://agent-compose:7412" and
    (.services[$owner].ports | length == 1) and
    any(.services[$owner].ports[]; .host_ip == "127.0.0.1" and .target == 7410 and .published == "7410") and
    all(.services[].ports[]?; .target != 7412)
  ' >/dev/null <<<"$split_json"
done

# An explicit local override can publish both ports on loopback.
published_json=$(split_config -f - <<'YAML'
services:
  agent-compose:
    ports:
      - "127.0.0.1:7412:7412"
YAML
)
jq -e '
  .services["agent-compose"].ports as $ports |
  ($ports | map(.target) | sort) == [7410, 7412] and
  all($ports[]; .host_ip == "127.0.0.1" and .published == (.target | tostring))
' >/dev/null <<<"$published_json"

# The KVM overlay moves the VM runtime out of the daemon and into the
# sandbox-host service. The daemon joins the shared network namespace, drops
# its own published port, and no longer needs privilege or /dev/kvm.
jq -e '
  .services["agent-compose"] as $service |
  $service.privileged != true and
  (($service.devices // []) | length == 0) and
  $service.network_mode == "service:netns" and
  ($service.depends_on | has("netns") and has("sandbox-host")) and
  (($service.ports // []) | length == 0) and
  any($service.volumes[]; .source == "/var/run/docker.sock" and .target == "/var/run/docker.sock") and
  any($service.volumes[]; .source == "sandbox-host-run" and .target == "/run/agent-compose")
' >/dev/null <<<"$kvm_json"

# The netns service holds the shared network namespace, so a sandbox-host
# restart cannot strand the daemon in a stale one: it carries the loopback 7410
# port and the `agent-compose` alias, only sleeps, needs no privilege, and uses
# the sandbox-host image so no extra image has to be pulled or mirrored.
jq -e '
  .services["netns"] as $netns |
  $netns.privileged != true and
  (($netns.devices // []) | length == 0) and
  (($netns.volumes // []) | length == 0) and
  $netns.restart == "always" and
  $netns.entrypoint == ["/usr/bin/tini", "--", "sleep", "infinity"] and
  $netns.image == .services["sandbox-host"].image and
  any($netns.ports[]; .host_ip == "127.0.0.1" and .target == 7410 and .published == "7410") and
  any($netns.networks.default.aliases[]; . == "agent-compose")
' >/dev/null <<<"$kvm_json"

# sandbox-host owns the VM processes: privileged, /dev/kvm, and the shared
# socket volume. It joins the netns namespace instead of holding one, so it
# publishes no port and declares no network alias of its own.
jq -e --arg data_source "$ROOT_DIR/data" '
  .services["sandbox-host"] as $host |
  $host.privileged == true and
  (($host.devices // []) | length == 1) and
  (
    $host.devices[0] == "/dev/kvm:/dev/kvm" or
    (
      $host.devices[0].source == "/dev/kvm" and
      $host.devices[0].target == "/dev/kvm" and
      $host.devices[0].permissions == "rwm"
    )
  ) and
  $host.command == ["sandbox-host"] and
  $host.network_mode == "service:netns" and
  ($host.depends_on | has("netns")) and
  (($host.ports // []) | length == 0) and
  ($host.networks == null) and
  any($host.volumes[]; .source == "/var/run/docker.sock" and .target == "/var/run/docker.sock") and
  any($host.volumes[]; .source == $data_source and .target == "/data") and
  any($host.volumes[]; .source == "sandbox-host-run" and .target == "/run/agent-compose")
' >/dev/null <<<"$kvm_json"

# The shared socket volume is declared at the project level.
jq -e '.volumes["sandbox-host-run"] != null' >/dev/null <<<"$kvm_json"

# The sandbox-host image must not fall back to AGENT_COMPOSE_IMAGE: a daemon-only
# upgrade advances AGENT_COMPOSE_IMAGE and must not recreate the host (which
# would tear down its VMs). Render with AGENT_COMPOSE_IMAGE pinned to a sentinel
# and assert the host keeps its own default.
host_image_json=$(env \
  -u COMPOSE_FILE \
  -u COMPOSE_PROFILES \
  -u AGENT_COMPOSE_SANDBOX_HOST_IMAGE \
  AGENT_COMPOSE_IMAGE=example.invalid/daemon:upgraded \
  docker compose \
    --project-directory "$ROOT_DIR" \
    --env-file "$ROOT_DIR/.env.example" \
    -f "$ROOT_DIR/docker-compose.yml" \
    -f "$ROOT_DIR/docker-compose.kvm.yml" \
    config --format json)

jq -e '
  .services["agent-compose"].image == "example.invalid/daemon:upgraded" and
  .services["sandbox-host"].image == "chaitin/agent-compose:latest" and
  .services["netns"].image == "chaitin/agent-compose:latest"
' >/dev/null <<<"$host_image_json"

# The daemon's identity (image, working directory, environment) is preserved
# when the KVM overlay is applied.
jq -e --argjson base "$base_json" '
  ($base.services["agent-compose"].image == .services["agent-compose"].image) and
  ($base.services["agent-compose"].working_dir == .services["agent-compose"].working_dir) and
  ($base.services["agent-compose"].environment == .services["agent-compose"].environment)
' >/dev/null <<<"$kvm_json"

jq -e '
  .services["agent-compose"] as $service |
  $service.build != null and
  $service.privileged != true and
  (($service.devices // []) | length == 0)
' >/dev/null <<<"$local_json"

jq -e '
  (.services["agent-compose"].networks | has("default")) and
  (.services["agent-compose"].networks | has("sandbox")) and
  (.services["agent-compose"].networks | has("sandbox_strict")) and
  (.networks.sandbox.name == "agent-compose-sandbox") and
  (.networks.sandbox_strict.name == "agent-compose-sandbox-strict") and
  (.networks.sandbox_strict.internal == true) and
  (.services["agent-compose"].environment.DOCKER_SANDBOX_NETWORK == "agent-compose-sandbox") and
  (.services["agent-compose"].environment.DOCKER_SANDBOX_NETWORK_STRICT == "false")
' >/dev/null <<<"$sandbox_json"

# The strict profile is opt-in through .env, so shell/.env interpolation selects
# the internal network without editing the installer-managed overlay.
strict_sandbox_json=$(
  DOCKER_SANDBOX_NETWORK=agent-compose-sandbox-strict \
    DOCKER_SANDBOX_NETWORK_STRICT=true \
    compose_config -f "$ROOT_DIR/docker-compose.yml" -f "$ROOT_DIR/docker-compose.sandbox-network.yml"
)
jq -e '
  (.services["agent-compose"].environment.DOCKER_SANDBOX_NETWORK == "agent-compose-sandbox-strict") and
  (.services["agent-compose"].environment.DOCKER_SANDBOX_NETWORK_STRICT == "true")
' >/dev/null <<<"$strict_sandbox_json"

printf 'Compose base, KVM overlay, sandbox-network overlay, and local build override contracts passed\n'
