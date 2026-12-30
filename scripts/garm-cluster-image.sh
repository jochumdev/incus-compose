#!/usr/bin/env bash
set -euo pipefail
# Copyright (c) 2026 René Jochum <rene@jochum.dev>
# This script is released into the public domain or under CC0-1.0.
# Use it however you want, no restrictions.

# Builds a GARM runner image that carries a self-contained 3-node OVN + Incus
# cluster inside itself. One container launched from this image boots a
# management Incus daemon (L1), which launches three node containers (L2) from
# the ovn-cluster image; those three form the OVN DB + Incus cluster. CI jobs
# running on the runner talk to the cluster through the L2 node addresses on
# the L1 internal network, or through the runner user's local-https remote,
# which runner-incus-group points at the bootstrap node. When the ephemeral
# runner is destroyed, the cluster dies with it - nothing leaks onto the host.
#
# The nesting chain:
#
#   Host Incus (L0)
#    └── GARM runner container (L1, security.nesting=true + security.privileged=true)
#         └── management Incus daemon
#              ├── node1 container (L2) → nested Incus + OVN
#              ├── node2 container (L2) → nested Incus + OVN
#              └── node3 container (L2) → nested Incus + OVN
#                   └── 3-node OVN DB + Incus cluster
#
# This script depends on the ovn-cluster image (built by
# scripts/ovn-cluster-node.sh): it is exported as a tarball and baked into
# the runner image, then imported into the management daemon's image store at
# boot. If the ovn-cluster image does not exist on the host, this script
# builds it first.
#
# The CI runner toolchain (runner user, Go, gotestsum, golangci-lint, just,
# module cache, registry mirrors, GitHub runner) is the same as garm-image.sh
# provides - this image is a drop-in replacement for a garm-runner-* image when
# a job needs a clustered OVN backend.

if [[ -f .env ]]; then
    # shellcheck source=/dev/null
    source .env
fi

REMOTE="${CLUSTER_RUNNER_INCUS_REMOTE:-local}"
BASE_IMAGE="${CLUSTER_RUNNER_BASE_IMAGE:-images:debian/trixie/cloud}"
RAMDISK_SIZE="${CLUSTER_RUNNER_RAMDISK_SIZE:-12g}"
BUILDER="${CLUSTER_RUNNER_BUILDER:-cluster-runner-image-builder}"
ALIAS="${CLUSTER_RUNNER_IMAGE_ALIAS:-garm-runner-cluster}"
NODE_IMAGE="${CLUSTER_RUNNER_NODE_IMAGE:-ovn-cluster}"
MODULE_URL="${GARM_MODULE_URL:-https://raw.githubusercontent.com/lxc/incus-compose}"
MODULE_REF="${GARM_MODULE_REF:-main}"
RUNNER_VERSION="${GARM_RUNNER_VERSION:-}"
REGISTRY_DOMAIN="${GARM_REGISTRY_DOMAIN:-${REGISTRY_DOMAIN:-}}"
APT_CACHER="${APT_CACHER_NG:-}"
APT_CACHER_PORT="${APT_CACHER_PORT:-3142}"
APT_PROXY=""

export INCUS_PROJECT="${GARM_INCUS_PROJECT:-ic-runners}"
export CLUSTER_INCUS_PROJECT="${INCUS_PROJECT}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

step() { echo "==> $*" >&2; }
warn() { echo "!!  $*" >&2; }
die() {
    echo "!!  $*" >&2
    exit 1
}

usage() {
    cat <<EOF
Usage: $(basename "$0") [-h]

Builds the self-contained cluster runner image as ${ALIAS}. One container
launched from it boots a 3-node OVN + Incus cluster inside itself.

Requires the ${NODE_IMAGE} image (built by ovn-cluster-node.sh); builds it
first if missing.

Environment:
  CLUSTER_RUNNER_INCUS_REMOTE    Incus remote to build on (default: ${REMOTE})
  CLUSTER_RUNNER_BASE_IMAGE      Container image to start from (default: ${BASE_IMAGE})
  CLUSTER_RUNNER_RAMDISK_SIZE    size= of the /var/lib/incus tmpfs (default: ${RAMDISK_SIZE})
  CLUSTER_RUNNER_BUILDER         Builder container name (default: ${BUILDER})
  CLUSTER_RUNNER_IMAGE_ALIAS     Published image alias (default: ${ALIAS})
  CLUSTER_RUNNER_NODE_IMAGE      Node image to embed (default: ${NODE_IMAGE})
  GARM_MODULE_URL                Where go.mod and go.sum come from
  GARM_MODULE_REF                Branch or tag of it to take them from
  GARM_RUNNER_VERSION            actions/runner release to install (default: ${RUNNER_VERSION:-latest})
  GARM_REGISTRY_DOMAIN           Domain of the OCI mirrors
  INCUS_PROJECT                  Project to build and publish in (default: ${INCUS_PROJECT})
  APT_CACHER_NG                  apt-cacher-ng host or URL
  APT_CACHER_PORT                Port to assume for it (default: ${APT_CACHER_PORT})
EOF
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
    usage
    exit 0
fi

if [[ -n "${APT_CACHER}" ]]; then
    APT_PROXY="${APT_CACHER%/}"
    if [[ "${APT_PROXY}" != http://* && "${APT_PROXY}" != https://* ]]; then
        APT_PROXY="http://${APT_PROXY}"
    fi
    if [[ ! "${APT_PROXY}" =~ :[0-9]+$ ]]; then
        APT_PROXY="${APT_PROXY}:${APT_CACHER_PORT}"
    fi
fi

REPO_URL="https://pkgs.zabbly.com/incus/stable"
if [[ -n "${APT_PROXY}" ]]; then
    REPO_URL="${APT_PROXY}/HTTPS///${REPO_URL#https://}"
fi

GO_VERSION="${GARM_GO_VERSION:-$(
    sed -n 's|^FROM .*/golang:\([0-9][0-9.]*\)-.*|\1|p' \
        "${ROOT}/container/ic-healthd/Containerfile" | head -n1
)}"

if [[ -z "${GO_VERSION}" ]]; then
    die "cannot read the Go version from container/ic-healthd/Containerfile"
fi

# --- Ensure the node image exists, then export it as a tarball --------------

ensure_node_image() {
    if incus image show "${REMOTE}:${NODE_IMAGE}" >/dev/null 2>&1; then
        step "Node image ${NODE_IMAGE} exists"
        return
    fi

    step "Node image ${NODE_IMAGE} not found, building it first"
    "${ROOT}/scripts/ovn-cluster-node.sh"
}

export_node_image() {
    local tarball="${ROOT}/work/${NODE_IMAGE}"
    mkdir -p "$(dirname "${tarball}")"

    step "Exporting ${NODE_IMAGE} to ${tarball}.tar.gz"
    incus image export "${REMOTE}:${NODE_IMAGE}" "${tarball}"
}

# --- The install script ------------------------------------------------------

INSTALL_SCRIPT=$(
    cat <<'EOF'
#!/bin/bash
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive

APT_PROXY="APT_PROXY_PLACEHOLDER"
REPO_URL="REPO_URL_PLACEHOLDER"
RAMDISK_SIZE="RAMDISK_SIZE_PLACEHOLDER"
GO_VERSION="GO_VERSION_PLACEHOLDER"
MODULE_URL="MODULE_URL_PLACEHOLDER"
MODULE_REF="MODULE_REF_PLACEHOLDER"
RUNNER_VERSION="RUNNER_VERSION_PLACEHOLDER"
REGISTRY_DOMAIN="REGISTRY_DOMAIN_PLACEHOLDER"
IMAGE_NAME="IMAGE_NAME_PLACEHOLDER"
NODE_IMAGE="NODE_IMAGE_PLACEHOLDER"

if [[ -n "${APT_PROXY}" ]]; then
    proxy_host="${APT_PROXY#*://}"
    proxy_host="${proxy_host%%:*}"
    cat >/etc/apt/apt.conf.d/00proxy <<PROXY_EOF
Acquire::http::Proxy "${APT_PROXY}";
Acquire::http::Proxy::${proxy_host} "DIRECT";
PROXY_EOF
fi

echo "==> Installing the base packages"
apt-get update -q
apt-get install -y -q curl gpg ca-certificates git gcc podman jq shellcheck sudo pigz

echo "==> Adding the Incus repository"
mkdir -p /etc/apt/keyrings/
curl -fsSL https://pkgs.zabbly.com/key.asc -o /etc/apt/keyrings/zabbly.asc

cat > /etc/apt/sources.list.d/zabbly-incus.sources <<SOURCES_EOF
Enabled: yes
Types: deb
URIs: ${REPO_URL}
Suites: $(. /etc/os-release && echo "${VERSION_CODENAME}")
Components: main
Architectures: $(dpkg --print-architecture)
Signed-By: /etc/apt/keyrings/zabbly.asc
SOURCES_EOF

apt-get update -q

policy="$(apt-cache policy incus-base)"
if ! grep -q zabbly <<<"${policy}"; then
    echo "Error: the Zabbly repository is not usable, incus-base would come from Debian instead" >&2
    echo "${policy}" >&2
    exit 1
fi

apt-get install -y -q incus-base

# AppArmor conflicts with the nested daemon's own profiles, and this image only
# ever runs inside a container where the host's AppArmor already applies.
systemctl disable --now apparmor >/dev/null 2>&1 || true
systemctl mask apparmor >/dev/null 2>&1 || true

echo "==> Installing the Go toolchain (${GO_VERSION})"
go_arch=amd64
if [[ "$(dpkg --print-architecture)" == "arm64" ]]; then
    go_arch=arm64
fi

curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${go_arch}.tar.gz" -o /tmp/go.tar.gz
tar -C /usr/local -xzf /tmp/go.tar.gz
rm -f /tmp/go.tar.gz
echo 'export PATH=/usr/local/go/bin:$PATH' >/etc/profile.d/go.sh
echo 'export CGO_ENABLED=1' >>/etc/profile.d/go.sh

echo "==> Installing just"
curl --proto '=https' --tlsv1.2 -sSf https://just.systems/install.sh |
    bash -s -- --to /usr/local/bin

echo "==> Installing the test tools"
GOBIN=/usr/local/bin /usr/local/go/bin/go install gotest.tools/gotestsum@latest
GOBIN=/usr/local/bin /usr/local/go/bin/go install \
    github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest

echo "==> Installing the cluster boot orchestrator"

# cluster-up runs inside the runner container at boot. It starts the
# management Incus daemon (L1), imports the embedded node image, launches
# three L2 node containers, and forms the OVN DB + Incus cluster - the same
# dance scripts/ovn-cluster.sh performs on the host, but entirely inside this
# one container. When it finishes it writes /etc/cluster-ready; CI jobs wait
# for that file before using the cluster.
#
# The L2 nodes are launched from the embedded ovn-cluster image, which carries
# its own ovn-cluster-init service. That service polls for
# /etc/ovn-cluster/node.conf inside each L2 container; cluster-up pushes the
# confs in the same order ovn-cluster.sh does: bootstrap first, wait for its
# join tokens, then the two join nodes.

cat >/usr/local/sbin/cluster-up <<'CLUSTER_UP_EOF'
#!/bin/bash
set -euo pipefail

READY=/etc/cluster-ready
NODE_IMAGE="__NODE_IMAGE__"
NODE_IMAGE_TARBALL=/opt/cluster/node-image.tar.gz
L1_NETWORK=clusterbr0
L1_NETWORK_ADDRESS=10.201.0.1/24
NODE_IPS=(10.201.0.11 10.201.0.12 10.201.0.13)
NODE_NAMES=(node1 node2 node3)

UPLINK="${CLUSTER_RUNNER_UPLINK:-ic-ovn-uplink0}"
UPLINK_ADDRESS="${CLUSTER_RUNNER_UPLINK_ADDRESS:-10.202.0.1/23}"
UPLINK_DHCP_RANGE="${CLUSTER_RUNNER_UPLINK_DHCP_RANGE:-10.202.0.65-10.202.0.254}"
UPLINK_OVN_RANGE="${CLUSTER_RUNNER_UPLINK_OVN_RANGE:-10.202.1.1-10.202.1.254}"

log() { echo "cluster-up: $*" >&2; }
die() { log "$*"; exit 1; }

# --- L1 management daemon ---------------------------------------------------

log "starting the management Incus daemon"

# The management daemon's state lives on the container's rootfs, not a
# ramdisk: it must survive long enough to launch the L2 nodes and form the
# cluster, and the runner container itself is ephemeral.
systemctl enable --now incus.socket
incus admin waitready --timeout=120

# Initialise L1 with a dir storage pool and an internal bridge network. The
# L2 nodes get static IPs on this network; the cluster's Geneve tunnels and
# DB replication run over it.
if ! incus storage show default >/dev/null 2>&1; then
    incus storage create default dir
fi

if ! incus network show "${L1_NETWORK}" >/dev/null 2>&1; then
    incus network create "${L1_NETWORK}" \
        ipv4.address="${L1_NETWORK_ADDRESS}" \
        ipv4.nat=true \
        ipv6.address=none
fi

incus profile device add default root disk path=/ pool=default 2>/dev/null || true

# The L2 node containers need nesting + privileged to run their own nested
# Incus + OVN. Set on the profile so every launch inherits them.
incus profile set default security.nesting=true
incus profile set default security.privileged=true

# --- Import the embedded node image ------------------------------------------

log "importing the node image ${NODE_IMAGE}"
if [[ -f "${NODE_IMAGE_TARBALL}" ]]; then
    incus image import "${NODE_IMAGE_TARBALL}" --alias "${NODE_IMAGE}" 2>/dev/null || \
        log "node image already imported"
else
    die "node image tarball missing at ${NODE_IMAGE_TARBALL}"
fi

# --- Launch the L2 node containers -------------------------------------------

for i in "${!NODE_NAMES[@]}"; do
    name="${NODE_NAMES[$i]}"
    ip="${NODE_IPS[$i]}"

    if incus info "${name}" >/dev/null 2>&1; then
        log "${name} already exists"
        continue
    fi

    log "launching ${name} (${ip})"
    incus launch "${NODE_IMAGE}" "${name}" \
        --network "${L1_NETWORK}" \
        --device eth0,ipv4.address="${ip}"
done

# Wait for the L2 containers to boot and their ovn-cluster-init to start
# polling for node.conf.
sleep 5

# --- Push node confs and form the cluster ------------------------------------

push_conf() {
    local name="$1" role="$2" ip="$3" token="${4:-}"
    local peer_ips="${NODE_IPS[*]}"
    local conf="ROLE=${role}
NODE_NAME=${name}
NODE_IP=${ip}
PEER_IPS=\"${peer_ips}\""

    if [[ -n "${token}" ]]; then
        conf+="
INCUS_JOIN_TOKEN=${token}"
    fi

    log "pushing ${role} conf to ${name}"
    echo "${conf}" | incus exec "${name}" -- bash -c 'cat > /etc/ovn-cluster/node.conf'
}

wait_for_file() {
    local name="$1" path="$2" timeout="${3:-180}"
    local waited=0
    until incus exec "${name}" -- test -f "${path}" 2>/dev/null; do
        if [[ "${waited}" -ge "${timeout}" ]]; then
            die "${path} never appeared on ${name}"
        fi
        waited=$((waited + 1))
        sleep 1
    done
}

push_conf node1 bootstrap "${NODE_IPS[0]}"
log "waiting for bootstrap to write join tokens"
wait_for_file node1 /etc/ovn-cluster/tokens.env 180

tok2="$(incus exec node1 -- sed -n 's/^INCUS_JOIN_TOKEN_node2=//p' /etc/ovn-cluster/tokens.env)"
tok3="$(incus exec node1 -- sed -n 's/^INCUS_JOIN_TOKEN_node3=//p' /etc/ovn-cluster/tokens.env)"

push_conf node2 join "${NODE_IPS[1]}" "${tok2}"
push_conf node3 join "${NODE_IPS[2]}" "${tok3}"

# --- Wait for cluster formation -----------------------------------------------

log "waiting for all three nodes to join the Incus cluster"
waited=0
until [[ "$(incus exec node1 -- incus cluster list --format json 2>/dev/null | jq 'length' 2>/dev/null || echo 0)" -eq 3 ]]; do
    if [[ "${waited}" -ge 180 ]]; then
        for n in "${NODE_NAMES[@]}"; do
            log "--- ${n} cluster-init log ---"
            incus exec "${n}" -- journalctl -u ovn-cluster-init --no-pager -n 30 2>/dev/null || true
        done
        die "cluster did not reach 3 members"
    fi
    waited=$((waited + 1))
    sleep 2
done

log "cluster formed"
incus exec node1 -- incus cluster list

# --- Post-formation configuration ---------------------------------------------

# Clustered dir storage pool: --target per member, then finalise.
for name in "${NODE_NAMES[@]}"; do
    incus exec node1 -- incus storage create default dir --target="${name}" 2>/dev/null || true
done
incus exec node1 -- incus storage create default dir 2>/dev/null || true
incus exec node1 -- incus profile device add default root disk path=/ pool=default 2>/dev/null || true

# The cluster's own default profile also carries nesting + privileged, so
# containers launched inside the cluster can themselves nest (L3).
incus exec node1 -- incus profile set default security.nesting=true
incus exec node1 -- incus profile set default security.privileged=true

# The API must answer on every address, not just the cluster member address:
# what runs inside instances (ic-dns, the e2e fixtures) reaches it through
# their bridge gateway, which refuses the connection while the daemon binds
# only the member address. core.https_address is member-local, so each node
# gets its own pass; cluster traffic keeps using cluster.https_address.
for name in "${NODE_NAMES[@]}"; do
    incus exec node1 -- incus config set core.https_address='[::]:8443' --target="${name}"
done

# OVN uplink: a bridge in the default project with OVN ranges, the shape
# setup-nested-incus.sh preseeds on standalone nodes. OVN networks refuse to
# create on a cluster without an allowed uplink, and incus-compose adopts the
# only default-project bridge with ovn.ranges automatically. Member-local
# like the storage pool: --target per member, then finalise. No external
# interface - outbound from instances stays a separate concern.
if ! incus exec node1 -- incus network show "${UPLINK}" >/dev/null 2>&1; then
    log "creating OVN uplink ${UPLINK} (${UPLINK_ADDRESS})"
    for name in "${NODE_NAMES[@]}"; do
        incus exec node1 -- incus network create "${UPLINK}" --type=bridge --target="${name}" 2>/dev/null || true
    done
    incus exec node1 -- incus network create "${UPLINK}" --type=bridge \
        ipv4.address="${UPLINK_ADDRESS}" \
        ipv6.address=none \
        ipv4.nat=true \
        ipv4.dhcp.ranges="${UPLINK_DHCP_RANGE}" \
        ipv4.ovn.ranges="${UPLINK_OVN_RANGE}"
fi

# Seed a network=none OVN network for capability detection.
incus exec node1 -- incus network create ic-ovn-seed --type=ovn network=none 2>/dev/null || true

# --- Ready --------------------------------------------------------------------

cat >"${READY}" <<READY_EOF
cluster: ready
nodes: ${NODE_IPS[*]}
node1: https://${NODE_IPS[0]}:8443
node2: https://${NODE_IPS[1]}:8443
node3: https://${NODE_IPS[2]}:8443
READY_EOF

log "cluster ready - ${READY}"
CLUSTER_UP_EOF

chmod 755 /usr/local/sbin/cluster-up

cat >/etc/systemd/system/cluster-up.service <<UNIT_EOF
[Unit]
Description=Bring up the self-contained 3-node OVN + Incus cluster
After=incus.socket network-online.target cloud-config.service
Wants=network-online.target
Requires=incus.socket
Before=cloud-final.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/cluster-up
TimeoutStartSec=600

[Install]
WantedBy=multi-user.target
UNIT_EOF

echo "==> Creating the runner user"

getent group incus-admin >/dev/null || groupadd --system incus-admin
if ! id runner >/dev/null 2>&1; then
    adduser --disabled-password --gecos "" --shell /bin/bash runner
fi
usermod -aG incus-admin runner

echo "==> Checking the image"

if ! id runner >/dev/null 2>&1; then
    echo "Error: the runner user does not exist" >&2
    exit 1
fi

runner_groups="$(id -nG runner)"
if ! tr ' ' '\n' <<<"${runner_groups}" | grep -qx incus-admin; then
    echo "Error: the runner user is not in incus-admin, only: ${runner_groups}" >&2
    exit 1
fi

echo "    runner: ${runner_groups}"

echo "==> Installing the GitHub runner"

# GARM's cloud-init skips both its runner download and installdependencies.sh
# when /home/runner/actions-runner exists, so both have to happen here.
if [[ -z "${RUNNER_VERSION}" ]]; then
    latest_url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' \
        https://github.com/actions/runner/releases/latest)"
    RUNNER_VERSION="${latest_url##*/v}"
fi

runner_arch=x64
if [[ "$(dpkg --print-architecture)" == "arm64" ]]; then
    runner_arch=arm64
fi

runner_dir=/home/runner/actions-runner
curl -fsSL "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/actions-runner-linux-${runner_arch}-${RUNNER_VERSION}.tar.gz" \
    -o /tmp/actions-runner.tar.gz
mkdir -p "${runner_dir}"
tar -C "${runner_dir}" -xzf /tmp/actions-runner.tar.gz
rm -f /tmp/actions-runner.tar.gz
"${runner_dir}/bin/installdependencies.sh"
chown -R runner:runner "${runner_dir}"

# Starts the bundled .NET runtime, so a missing library fails the build
# instead of a job.
su -l runner -c "'${runner_dir}/bin/Runner.Listener' --version"

echo "==> Warming the module cache from ${MODULE_URL}/${MODULE_REF}"

warm_dir="/tmp/incus-compose-modfiles"
if ! su -l runner -c "rm -rf '${warm_dir}' &&
    mkdir -p '${warm_dir}' &&
    curl -fsSL -o '${warm_dir}/go.mod' '${MODULE_URL}/${MODULE_REF}/go.mod' &&
    curl -fsSL -o '${warm_dir}/go.sum' '${MODULE_URL}/${MODULE_REF}/go.sum' &&
    cd '${warm_dir}' &&
    go mod download"; then
    echo "Warning: could not pre-fetch the modules of" \
        "${MODULE_URL}/${MODULE_REF}; jobs will download them themselves" >&2
fi
rm -rf "${warm_dir}"

echo "==> Pointing the registries at their mirrors"

registry_pairs="docker.io:docker-registry ghcr.io:ghcr-registry quay.io:quay-registry registry.gitlab.com:gitlab-registry"
runner_home="$(getent passwd runner | cut -d: -f6)"

if [[ -z "${REGISTRY_DOMAIN}" ]]; then
    echo "Warning: REGISTRY_DOMAIN is unset, jobs will use the real registries" >&2
else
    podman_conf="/tmp/registries.conf"
    echo 'unqualified-search-registries = ["docker.io"]' >"${podman_conf}"

    for pair in ${registry_pairs}; do
        registry="${pair%%:*}"
        mirror="${pair#*:}.${REGISTRY_DOMAIN}"

        su -l runner -c "incus remote rm '${registry}' >/dev/null 2>&1 || true;
            incus remote add --protocol=oci '${registry}' 'https://${mirror}' >/dev/null"

        {
            echo
            echo '[[registry]]'
            echo "prefix = \"${registry}\""
            echo "location = \"${registry}\""
            echo
            echo '[[registry.mirror]]'
            echo "location = \"${mirror}\""
        } >>"${podman_conf}"
    done

    install -d -o runner -g runner "${runner_home}/.config/containers"
    install -o runner -g runner -m 644 "${podman_conf}" \
        "${runner_home}/.config/containers/registries.conf"
    rm -f "${podman_conf}"
fi

echo "==> Adding the boot-time runner user setup"

# Same as garm-image.sh: everything that has to do with the runner user happens
# here, after waiting for the user. The unit runs after cluster-up.service -
# the nodes must exist before the certificate can be trusted on them - and
# before cloud-final.service, where GARM starts the runner.
cat >/usr/local/sbin/runner-incus-group <<'RUNNER_GROUP_EOF'
#!/bin/sh
set -eu

waited=0
until id runner >/dev/null 2>&1; do
    if [ "${waited}" -ge 120 ]; then
        echo "The runner user was never created" >&2
        exit 1
    fi
    waited=$((waited + 1))
    sleep 1
done

if ! id -nG runner | tr ' ' '\n' | grep -qx incus-admin; then
    usermod -aG incus-admin runner
fi

runner_home="$(getent passwd runner | cut -d: -f6)"
if [ ! -f "${runner_home}/.config/incus/client.crt" ]; then
    su -l runner -c 'incus remote generate-certificate'
fi

if ! incus config trust add-certificate "${runner_home}/.config/incus/client.crt" \
    --restricted=false >/dev/null 2>&1; then
    echo "Warning: could not trust ${runner_home}/.config/incus/client.crt" >&2
fi

# The cluster nodes trust the same certificate, so CI jobs reach them over
# HTTPS. cluster-up formed them before this unit runs and recorded them in
# /etc/cluster-ready.
ready=/etc/cluster-ready
node1_url="$(sed -n 's/^node1: //p' "${ready}" 2>/dev/null || true)"
if [ -z "${node1_url}" ]; then
    echo "Error: ${ready} missing or incomplete - cluster-up did not finish" >&2
    exit 1
fi

grep -o '^node[0-9][0-9]*' "${ready}" | while read -r name; do
    incus file push "${runner_home}/.config/incus/client.crt" "${name}/root/client.crt"
    incus exec "${name}" -- incus config trust add-certificate /root/client.crt --restricted=false 2>/dev/null || true
    incus exec "${name}" -- rm -f /root/client.crt
done

# The local-https remote for jobs that ask for it through INCUS_REMOTE - the
# CI workflows run with it set - pointing at the cluster's bootstrap node.
# Removed and re-added on every boot because the client caches the server's
# certificate under the remote's name. --accept-certificate because the prompt
# cannot be answered from a unit.
if ! su -l runner -c "incus remote remove local-https >/dev/null 2>&1 || true;
    incus remote add local-https '${node1_url}' --accept-certificate"; then
    echo "Warning: could not add the local-https remote" >&2
fi
RUNNER_GROUP_EOF

chmod 755 /usr/local/sbin/runner-incus-group

cat >/etc/systemd/system/runner-incus-group.service <<'UNIT_EOF'
[Unit]
Description=Make sure the runner user can reach the management daemon and the cluster nodes
After=cloud-config.service incus.socket cluster-up.service
Before=cloud-final.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/runner-incus-group

[Install]
WantedBy=multi-user.target
UNIT_EOF

echo "==> Installing the node image tarball placeholder directory"

mkdir -p /opt/cluster

echo "==> Enabling services"

systemctl enable incus.socket cluster-up.service runner-incus-group.service

echo "==> Stamping the image"

cat >/etc/garm-runner-image <<STAMP_EOF
image: ${IMAGE_NAME}
built: $(date -u +%Y-%m-%dT%H:%M:%SZ)
script: scripts/garm-cluster-image.sh
runner: ${RUNNER_VERSION}
node-image: ${NODE_IMAGE}
STAMP_EOF

echo "==> Clearing the cloud-init state"
cloud-init clean --logs --seed >/dev/null 2>&1 ||
    rm -rf /var/lib/cloud/instance /var/lib/cloud/instances

echo "==> The image is ready"
EOF
)

# --- Build --------------------------------------------------------------------

check_project() {
    if [[ -z "${INCUS_PROJECT:-}" || "${INCUS_PROJECT}" == "default" ]]; then
        return
    fi

    incus project show "${REMOTE}:${INCUS_PROJECT}" >/dev/null 2>&1 ||
        die "project '${INCUS_PROJECT}' does not exist on remote '${REMOTE}'"
}

ensure_node_image
export_node_image

NODE_TARBALL="${ROOT}/work/${NODE_IMAGE}.tar.gz"

check_project

step "Image: ${ALIAS} (self-contained 3-node cluster runner)"
incus delete --force "${REMOTE}:${BUILDER}" >/dev/null 2>&1 || true

step "Launching ${BUILDER}"
incus launch "${BASE_IMAGE}" "${REMOTE}:${BUILDER}"

step "Waiting for its network"
for _ in {1..60}; do
    if incus exec "${REMOTE}:${BUILDER}" -- getent hosts deb.debian.org >/dev/null 2>&1; then
        break
    fi
    sleep 1
done

step "Installing into ${BUILDER}, this takes a few minutes"
echo "${INSTALL_SCRIPT}" |
    sed -e "s|REPO_URL_PLACEHOLDER|${REPO_URL}|g" \
        -e "s|APT_PROXY_PLACEHOLDER|${APT_PROXY}|g" \
        -e "s|RAMDISK_SIZE_PLACEHOLDER|${RAMDISK_SIZE}|g" \
        -e "s|GO_VERSION_PLACEHOLDER|${GO_VERSION}|g" \
        -e "s|MODULE_URL_PLACEHOLDER|${MODULE_URL}|g" \
        -e "s|MODULE_REF_PLACEHOLDER|${MODULE_REF}|g" \
        -e "s|RUNNER_VERSION_PLACEHOLDER|${RUNNER_VERSION}|g" \
        -e "s|REGISTRY_DOMAIN_PLACEHOLDER|${REGISTRY_DOMAIN}|g" \
        -e "s|IMAGE_NAME_PLACEHOLDER|${ALIAS}|g" \
        -e "s|NODE_IMAGE_PLACEHOLDER|${NODE_IMAGE}|g" |
    incus exec "${REMOTE}:${BUILDER}" -- bash -c 'cat >/tmp/install.sh'
incus exec "${REMOTE}:${BUILDER}" -- bash /tmp/install.sh

step "Copying the node image tarball into ${BUILDER}"
incus file push "${NODE_TARBALL}" "${REMOTE}:${BUILDER}/opt/cluster/node-image.tar.gz"

# Substitute the node image name into the embedded cluster-up script.
incus exec "${REMOTE}:${BUILDER}" -- \
    sed -i "s|__NODE_IMAGE__|${NODE_IMAGE}|g" /usr/local/sbin/cluster-up

step "Stopping ${BUILDER}"
incus stop "${REMOTE}:${BUILDER}"

step "Publishing as ${ALIAS}"
incus image delete "${REMOTE}:${ALIAS}" >/dev/null 2>&1 || true
incus publish "${REMOTE}:${BUILDER}" "${REMOTE}:" --alias "${ALIAS}"

step "Deleting ${BUILDER}"
incus delete --force "${REMOTE}:${BUILDER}"

# Clean up the exported tarball - it is baked into the image now.
rm -f "${NODE_TARBALL}"

step "Done: ${ALIAS}"
step "Launch one container from it and the cluster boots inside itself."
step "CI jobs wait for /etc/cluster-ready, then reach nodes at 10.201.0.11-13."
step "The runner user's local-https remote points at the bootstrap node."
