#!/usr/bin/env bash
set -euo pipefail
# Copyright (c) 2026 René Jochum <rene@jochum.dev>
# This script is released into the public domain or under CC0-1.0.
# Use it however you want, no restrictions.

# Builds the base image GARM launches its Incus runner containers from. The
# image carries the test toolchain and an Incus whose state lives in a ramdisk,
# because a GARM runner is ephemeral: nothing on it has to survive the job.
#
# Six things are not obvious:
#
#   The daemon must not touch /var/lib/incus before the ramdisk unit has mounted
#   the tmpfs there - a daemon that initialised its database before the mount
#   would have that database hidden by it, and the preseed would land on an
#   empty one. incus.socket gets a drop-in that Requires/After the ramdisk
#   unit instead of masking the socket (a masked unit refuses even
#   dependency starts, which left the daemon down entirely).
#
#   The base image is a cloud variant because GARM installs and registers the
#   runner itself through cloud-init user data. Nothing else here needs
#   cloud-init, so /var/lib/cloud is emptied before publishing to keep the
#   next instance from inheriting this one's instance-id.
#
#   size= is mandatory. An unsized tmpfs takes half of the host's RAM.
#
#   The runner user is created here rather than by GARM: garm-provider-common
#   hardcodes the groups of the user its cloud-init makes (sudo, adm, docker,
#   lxd, ...), which never includes incus-admin, the group of the nested
#   daemon's socket. cloud-init leaves an existing user's groups alone, so
#   creating it with that group in the image is enough - and a boot-time unit
#   repeats the group change for the case where an instance has no image user.
#
#   The tree is cloned and its modules downloaded as that user, before the
#   image is sealed: a runner is discarded after one job, so doing it per job
#   would download the same modules again for every one of them. GOMODCACHE
#   sits in the user's home, so it has to be that user who runs go.
#
#   The GitHub runner and the packages it needs are in the image too. GitHub
#   makes an outdated runner update itself, which is a download per job again,
#   so rebuild the images when a new actions/runner is released.

if [[ -f .env ]]; then
    # shellcheck source=/dev/null
    source .env
fi

REMOTE="${GARM_INCUS_REMOTE:-local}"
BASE_IMAGE="${GARM_BASE_IMAGE:-images:debian/trixie/cloud}"
RAMDISK_SIZE="${GARM_RAMDISK_SIZE:-12g}"
BUILDER="${GARM_BUILDER:-garm-image-builder}"
MODULE_URL="${GARM_MODULE_URL:-https://raw.githubusercontent.com/lxc/incus-compose}"
MODULE_REF="${GARM_MODULE_REF:-main}"
RUNNER_VERSION="${GARM_RUNNER_VERSION:-}"
# Empty unless .env provides it, like create-runner.sh: without the domain
# there are no mirrors to point at.
REGISTRY_DOMAIN="${GARM_REGISTRY_DOMAIN:-${REGISTRY_DOMAIN:-}}"
APT_CACHER="${APT_CACHER_NG:-}"
APT_CACHER_PORT="${APT_CACHER_PORT:-3142}"
APT_PROXY=""

export INCUS_PROJECT="${GARM_INCUS_PROJECT:-ic-runners}"

# The same variants runner.sh sets up as its ICTs, differing the same way: the
# Zabbly repository, whether OVN is installed, and - for "custom" - the pool and
# the unmanaged bridge the nested daemon gets instead of a managed incusbr0.
IMAGES=(stable lts custom daily)

variant() {
    REPO_NAME=stable
    NESTED_POOL=default
    NESTED_BRIDGE=""
    OVN=true

    case "$1" in
        stable) ;;
        lts) REPO_NAME=lts-7.0 ;;
        daily) REPO_NAME=daily ;;
        custom)
            NESTED_POOL=local
            NESTED_BRIDGE=vmbr0
            OVN=false
            ;;
        *) die "unknown image '$1', known: ${IMAGES[*]}" ;;
    esac
}

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

step() { echo "==> $*" >&2; }
warn() { echo "!!  $*" >&2; }
die() {
    echo "!!  $*" >&2
    exit 1
}

usage() {
    local name
    local names=""
    local lines=""

    for name in "${IMAGES[@]}"; do
        variant "${name}"
        names+="${name}|"
        lines+="$(printf '\n        %-7s incus %-8s pool %-7s bridge %-5s ovn %s' \
            "${name}" "${REPO_NAME}" "${NESTED_POOL}" "${NESTED_BRIDGE:-none}" "${OVN}")"
    done

    cat <<EOF
Usage: $(basename "$0") -n <${names%|}> [-h]
       $(basename "$0") -a [-h]

Builds the runner image GARM launches its containers from, as
garm-runner-<name>, and deletes the builder container.

-a builds every variant above, in the order listed, by running this script
again with -n for each of them. The first failure stops the run.
${lines}

Environment:
  GARM_INCUS_REMOTE   Incus remote to build on (default: ${REMOTE})
  GARM_BASE_IMAGE     Container image to start from (default: ${BASE_IMAGE})
  GARM_RAMDISK_SIZE   size= of the /var/lib/incus tmpfs (default: ${RAMDISK_SIZE})
  GARM_BUILDER        Builder container name (default: ${BUILDER})
  GARM_MODULE_URL     Where go.mod and go.sum come from, a tree's raw base
                      (default: ${MODULE_URL})
  GARM_MODULE_REF     Branch or tag of it to take them from
                      (default: ${MODULE_REF})
  GARM_RUNNER_VERSION  actions/runner release to install
                      (default: ${RUNNER_VERSION:-latest})
  GARM_REGISTRY_DOMAIN  Domain of the OCI mirrors the runner user's incus and
                      podman are pointed at (default: ${REGISTRY_DOMAIN:-<none>})
  INCUS_PROJECT       Project to build and publish in (default: incus current)
  APT_CACHER_NG       apt-cacher-ng host or URL (default: ${APT_CACHER:-<none>})
  APT_CACHER_PORT     Port to assume for it (default: ${APT_CACHER_PORT})
EOF
}

# Normalise the cacher into a URL, the rules the other scripts use: a bare host
# gets a scheme, a portless one gets the default port.
if [[ -n "${APT_CACHER}" ]]; then
    APT_PROXY="${APT_CACHER%/}"

    if [[ "${APT_PROXY}" != http://* && "${APT_PROXY}" != https://* ]]; then
        APT_PROXY="http://${APT_PROXY}"
    fi

    if [[ ! "${APT_PROXY}" =~ :[0-9]+$ ]]; then
        APT_PROXY="${APT_PROXY}:${APT_CACHER_PORT}"
    fi
fi

# The toolchain the health daemon is built with, taken from its Containerfile
# rather than from go.mod: go.mod only states the minimum, so a runner built
# from it would be older than the one the tree is released with.
GO_VERSION="${GARM_GO_VERSION:-$(
    sed -n 's|^FROM .*/golang:\([0-9][0-9.]*\)-.*|\1|p' \
        "${ROOT}/container/ic-healthd/Containerfile" | head -n1
)}"

if [[ -z "${GO_VERSION}" ]]; then
    die "cannot read the Go version from container/ic-healthd/Containerfile"
fi

INSTALL_SCRIPT=$(
    cat <<'EOF'
#!/bin/bash
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive

APT_PROXY="APT_PROXY_PLACEHOLDER"
REPO_URL="REPO_URL_PLACEHOLDER"
RAMDISK_SIZE="RAMDISK_SIZE_PLACEHOLDER"
GO_VERSION="GO_VERSION_PLACEHOLDER"
NESTED_POOL="NESTED_POOL_PLACEHOLDER"
NESTED_BRIDGE="NESTED_BRIDGE_PLACEHOLDER"
OVN="OVN_PLACEHOLDER"
MODULE_URL="MODULE_URL_PLACEHOLDER"
MODULE_REF="MODULE_REF_PLACEHOLDER"
RUNNER_VERSION="RUNNER_VERSION_PLACEHOLDER"
REGISTRY_DOMAIN="REGISTRY_DOMAIN_PLACEHOLDER"
IMAGE_NAME="IMAGE_NAME_PLACEHOLDER"

if [[ -n "${APT_PROXY}" ]]; then
    proxy_host="${APT_PROXY#*://}"
    proxy_host="${proxy_host%%:*}"

    # The Zabbly URI points at the cacher itself, and without the exception apt
    # asks it to proxy to itself, which answers "503 Host not found".
    cat >/etc/apt/apt.conf.d/00proxy <<PROXY_EOF
Acquire::http::Proxy "${APT_PROXY}";
Acquire::http::Proxy::${proxy_host} "DIRECT";
PROXY_EOF
fi

echo "==> Installing the base packages"
apt-get update -q
# gcc: the test recipes build with -race, which requires cgo.
apt-get install -y -q curl gpg ca-certificates git gcc podman jq shellcheck sudo pigz isc-dhcp-client

if [[ "${OVN}" == "true" ]]; then
    echo "==> Installing OVN"
    apt-get install -y -q ovn-host ovn-central
fi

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

# apt-get update only warns when a repository fails, and Debian ships an Incus
# of its own - without this an unreachable Zabbly silently installs the wrong
# one. Captured rather than piped: grep -q would SIGPIPE apt-cache and pipefail
# reports that as the pipeline's status.
policy="$(apt-cache policy incus-base)"
if ! grep -q zabbly <<<"${policy}"; then
    echo "Error: the Zabbly repository is not usable, incus-base would come from Debian instead" >&2
    echo "${policy}" >&2
    exit 1
fi

apt-get install -y -q incus-base

# The daemon must not touch /var/lib/incus before incus-ramdisk.service has put
# the tmpfs there. The socket is therefore not masked - a masked unit refuses
# even dependency starts, which left the daemon down entirely - but ordered
# after the ramdisk by the drop-in written next to incus-ramdisk.service.
mkdir -p /etc/systemd/system/incus.socket.d
cat >/etc/systemd/system/incus.socket.d/10-ramdisk.conf <<'DROPIN_EOF'
[Unit]
Requires=incus-ramdisk.service
After=incus-ramdisk.service
DROPIN_EOF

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
# -race (used by the test recipes) needs cgo, and cgo is off by default when no
# C compiler was present at Go install time.
echo 'export CGO_ENABLED=1' >>/etc/profile.d/go.sh

echo "==> Installing just"
curl --proto '=https' --tlsv1.2 -sSf https://just.systems/install.sh |
    bash -s -- --to /usr/local/bin

echo "==> Installing the test tools"
GOBIN=/usr/local/bin /usr/local/go/bin/go install gotest.tools/gotestsum@latest
# Nothing in the tree pins this one either, so the image tracks the latest v2
# and the config in .golangci.yml says version: "2".
GOBIN=/usr/local/bin /usr/local/go/bin/go install \
    github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest

echo "==> Configuring the nested daemon"

# The variant's own choices live in the preseed, which is a file rather than a
# heredoc so the pool and the nic can be substituted into it here.
cat >/etc/incus-preseed.yaml <<'PRESEED_YAML_EOF'
# incus-compose refuses to cache images without an HTTPS address, which is what
# INCUS_COMPOSE_IMAGE_CACHE asks of the daemon (client.ErrServerNotListening),
# so the nested daemon listens the way setup-nested-incus.sh makes it. The
# wildcard stays: it is what lets the instances dial the daemon on the gateway
# of any network they are on, not only on incusbr0.
config:
  core.https_address: "[::]:8443"
networks:
- name: incusbr0
  type: bridge
  config:
    ipv4.address: 10.183.0.1/23
    ipv6.address: none
    ipv4.dhcp.ranges: 10.183.0.65-10.183.0.254
    ipv4.ovn.ranges: 10.183.1.1-10.183.1.254
storage_pools:
- name: @POOL@
  driver: dir
profiles:
- name: default
  devices:
    root:
      path: /
      pool: @POOL@
      type: disk
    eth0:
      name: eth0
      network: incusbr0
      type: nic
PRESEED_YAML_EOF

sed -i "s|@POOL@|${NESTED_POOL}|g" /etc/incus-preseed.yaml

# "custom" hands the instances a bridge of its own rather than the managed
# incusbr0, the way setup-nested-incus.sh -b does.
if [[ -n "${NESTED_BRIDGE}" ]]; then
    sed -i "s|      network: incusbr0|      nictype: bridged\n      parent: ${NESTED_BRIDGE}|" \
        /etc/incus-preseed.yaml

    echo "==> Preparing the unmanaged bridge ${NESTED_BRIDGE}"

    # The bridge is created and configured entirely by incus-bridge at boot:
    # it takes eth0's MAC over, and the builder's eth0 MAC is not the
    # instance's. Baked into the image it would be shared by every runner
    # built from it, and the bridge would collide on the network it is
    # plugged into before the runner ever called home. No networkd config
    # files: a single manager avoids conflicts on restart.
    cat >/usr/local/sbin/incus-bridge <<'BRIDGE_EOF'
#!/bin/sh
set -eu

bridge="__BRIDGE__"

log() { echo "incus-bridge: $*"; }

waited=0
while [ ! -e /sys/class/net/eth0 ]; do
    if [ "${waited}" -ge 60 ]; then
        log "eth0 never appeared"
        exit 1
    fi
    waited=$((waited + 1))
    sleep 1
done

mac="$(cat /sys/class/net/eth0/address)"
ip link add name "${bridge}" type bridge 2>/dev/null || true

# The bridge answers with eth0's MAC, so nothing addressed to the instance has
# to reach it through a promiscuous port, and its leases stay valid.
ip link set dev "${bridge}" address "${mac}"
ip link set dev "${bridge}" up

# The port is the whole point of the exercise: without one the bridge carries
# no traffic, and the nested instances get nothing from the network below it.
ip link set dev eth0 master "${bridge}"

waited=0
while [ ! -e "/sys/class/net/${bridge}/brif/eth0" ]; do
    if [ "${waited}" -ge 30 ]; then
        log "eth0 is not a port of ${bridge}"
        exit 1
    fi
    waited=$((waited + 1))
    sleep 1
done

log "eth0 (${mac}) is a port of ${bridge}"

# DHCP on the bridge itself: the address the nested daemon and the
# local-https remote bind to.
dhclient -v "${bridge}"
BRIDGE_EOF

    sed -i "s|__BRIDGE__|${NESTED_BRIDGE}|g" /usr/local/sbin/incus-bridge
    chmod 755 /usr/local/sbin/incus-bridge

    cat >/etc/systemd/system/incus-bridge.service <<UNIT_EOF
[Unit]
Description=Attach eth0 to the unmanaged bridge ${NESTED_BRIDGE}
After=systemd-networkd.service
Before=incus-preseed.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/incus-bridge

[Install]
WantedBy=multi-user.target
UNIT_EOF

    systemctl enable incus-bridge.service
fi

cat >/usr/local/sbin/incus-preseed <<'PRESEED_SCRIPT_EOF'
#!/bin/sh
set -e
incus admin waitready --timeout=120
incus admin init --preseed < /etc/incus-preseed.yaml
PRESEED_SCRIPT_EOF

# OVN is only useful where the host loaded the openvswitch module; without it
# the daemon still comes up and the OVN tests are the ones that skip.
if [[ "${OVN}" == "true" ]]; then
    cat >>/usr/local/sbin/incus-preseed <<'OVN_EOF'
ovs-vsctl set open_vswitch . \
    external_ids:ovn-remote=unix:/run/ovn/ovnsb_db.sock \
    external_ids:ovn-encap-type=geneve \
    external_ids:ovn-encap-ip=127.0.0.1 || true

# A permanent OVN network so the capability check has something to find
# instead of creating and deleting one, the seed setup-nested-incus.sh leaves.
incus network create ic-ovn-seed --type=ovn network=none || true
OVN_EOF
fi

chmod 755 /usr/local/sbin/incus-preseed

preseed_after="incus.socket incus-ramdisk.service"
if [[ -n "${NESTED_BRIDGE}" ]]; then
    preseed_after="${preseed_after} incus-bridge.service"
fi

cat >/etc/systemd/system/incus-preseed.service <<UNIT_EOF
[Unit]
Description=Initialise the ramdisk-backed Incus daemon
After=${preseed_after}
Requires=incus.socket

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/incus-preseed

[Install]
WantedBy=multi-user.target
UNIT_EOF

echo "==> Installing the ramdisk unit"

cat >/etc/systemd/system/incus-ramdisk.service <<UNIT_EOF
[Unit]
Description=Mount the Incus state in a ramdisk
DefaultDependencies=no
Before=incus.socket
After=local-fs.target

[Service]
Type=oneshot
RemainAfterExit=yes
# size= is not optional: an unsized tmpfs takes half of the host's RAM.
ExecStart=/bin/mount -t tmpfs -o size=${RAMDISK_SIZE},nr_inodes=1m tmpfs /var/lib/incus

[Install]
WantedBy=incus.socket
UNIT_EOF

systemctl enable incus.socket incus-ramdisk.service incus-preseed.service

echo "==> Creating the runner user"

# GARM's cloud-init normally creates the runner user, with the groups
# garm-provider-common hardcodes (sudo, adm, docker and lxd among them) -
# nothing Incus related, so "incus version" in a job fails on the socket at
# /var/lib/incus/unix.socket, which incusd owns as root:incus-admin (the
# package's incus.service passes --group incus-admin). Creating the user here
# instead fixes that: create_user() in cloudinit/distros only calls add_user
# when the user is missing, so the groups from user-data are ignored, while
# the sudo rules and the authorized keys are still applied. Shell and home
# directory therefore have to be right here - user-data can no longer set them.
getent group incus-admin >/dev/null || groupadd --system incus-admin
if ! id runner >/dev/null 2>&1; then
    adduser --disabled-password --gecos "" --shell /bin/bash runner
fi
usermod -aG incus-admin runner

echo "==> Checking the image"

# Without the runner user, or with one that cannot reach the nested daemon,
# the image only fails later, inside a job. Fail the build instead - and
# before the time the module cache below costs.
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

# A runner is torn down after its job, so without this every job downloads the
# same modules again. Only GOMODCACHE is reused - the job's checkout lands in
# its own workspace - and go.mod plus go.sum are all go mod download needs, so
# fetching those two files into a scratch directory beats a clone. What stays
# is the cache under the runner user's home, which is why it has to be that
# user who runs go.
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

# The same mirrors create-runner.sh gives a runner: without them a job pulls
# straight from docker.io/ghcr.io/quay.io, which is exactly what the mirror
# domain exists to avoid. They live in the runner user's home - its incus
# client config and podman's registry config - hence the su.
registry_pairs="docker.io:docker-registry ghcr.io:ghcr-registry quay.io:quay-registry registry.gitlab.com:gitlab-registry"
runner_home="$(getent passwd runner | cut -d: -f6)"

if [[ -z "${REGISTRY_DOMAIN}" ]]; then
    echo "Warning: REGISTRY_DOMAIN is unset, jobs will use the real registries" >&2
else
    podman_conf="/tmp/registries.conf"
    # Replaces /etc/containers/registries.conf in the home, so the search
    # registries are repeated here.
    echo 'unqualified-search-registries = ["docker.io"]' >"${podman_conf}"

    for pair in ${registry_pairs}; do
        registry="${pair%%:*}"
        mirror="${pair#*:}.${REGISTRY_DOMAIN}"

        su -l runner -c "incus remote rm '${registry}' >/dev/null 2>&1 || true;
            incus remote add --protocol=oci '${registry}' 'https://${mirror}' >/dev/null"

        # location is not optional next to a non-wildcard prefix; without it
        # the file does not parse and every podman lookup fails.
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

    su -l runner -c "incus remote list"
fi

echo "==> Adding the boot-time group check"

# What a runner can only be given once its instance is running: the daemon
# that has to accept it does not exist while the image is built.
#
# The group, because garm-provider-common's cloud-init creates the user with a
# group list that never includes incus-admin (a no-op when the image above
# created the user). The client certificate, because the trust store lives on
# the ramdisk and is empty on every boot, while an HTTPS remote - or ic-healthd
# handed the certificate - needs an entry. Unrestricted on purpose: a
# restricted certificate cannot read core.https_address, which incus-compose
# needs for image caching. All of it before cloud-final, where GARM starts the
# runner, so the actions-runner service sees the finished setup.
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
    --restricted=false >/dev/null; then
    echo "Warning: could not trust ${runner_home}/.config/incus/client.crt" >&2
fi

# The daemon keeps the wildcard core.https_address the preseed starts with, so
# its instances can dial it on the gateway of any network they are on, not
# only on incusbr0. What needs a concrete address is the remote below: the
# gateway of the managed bridge, or, when the instances are bridged onto the
# network below, the address this instance holds there. Below, because in that
# case it only exists once DHCP has run.
bridge="NESTED_BRIDGE_PLACEHOLDER"
waited=0
https_host=""
while [ -z "${https_host}" ]; do
    if [ -n "${bridge}" ]; then
        https_host="$(ip -4 -o addr show dev "${bridge}" 2>/dev/null |
            awk '{print $4; exit}' | cut -d/ -f1)"
    else
        https_host="$(incus network get incusbr0 ipv4.address 2>/dev/null |
            cut -d/ -f1)"
    fi

    if [ -z "${https_host}" ]; then
        if [ "${waited}" -ge 60 ]; then
            echo "Warning: no address to point the local-https remote at" >&2
            break
        fi
        waited=$((waited + 1))
        sleep 1
    fi
done

if [ -n "${https_host}" ]; then
    # The remote for jobs that ask for it through INCUS_REMOTE. Removed
    # and re-added on every boot because the client caches the server's
    # certificate under the remote's name while this daemon's own certificate
    # lives on the ramdisk, so the cached one is stale by then.
    # --accept-certificate because the prompt cannot be answered from a unit.
    if ! su -l runner -c "incus remote remove local-https >/dev/null 2>&1 || true;
        incus remote add local-https 'https://${https_host}:8443' --accept-certificate"; then
        echo "Warning: could not add the local-https remote" >&2
    fi
fi

# Let the daemon settle before cloud-final starts the GARM runner: without
# this the runner sometimes comes up while incus is still settling and the
# job's first incus commands fail.
sleep 5
RUNNER_GROUP_EOF

chmod 755 /usr/local/sbin/runner-incus-group

cat >/etc/systemd/system/runner-incus-group.service <<'UNIT_EOF'
[Unit]
Description=Make sure the runner user can reach the nested Incus daemon
After=cloud-config.service incus-preseed.service
Before=cloud-final.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/runner-incus-group

[Install]
WantedBy=multi-user.target
UNIT_EOF

systemctl enable runner-incus-group.service

echo "==> Stamping the image"

# So that an instance can say which image it came from: without this, telling
# a freshly built image from the one before it means comparing timestamps of
# files cloud-init may have created.
cat >/etc/garm-runner-image <<STAMP_EOF
image: ${IMAGE_NAME}
built: $(date -u +%Y-%m-%dT%H:%M:%SZ)
script: scripts/garm-image.sh
runner: ${RUNNER_VERSION}
STAMP_EOF

echo "==> Clearing the cloud-init state"
cloud-init clean --logs --seed >/dev/null 2>&1 ||
    rm -rf /var/lib/cloud/instance /var/lib/cloud/instances

echo "==> The image is ready"
EOF
)

# The project is taken from INCUS_PROJECT, which incus applies to every
# command. An unknown project only surfaces at the very end, when the image
# alias is looked up, so check it before spending minutes on the build.
check_project() {
    if [[ -z "${INCUS_PROJECT:-}" || "${INCUS_PROJECT}" == "default" ]]; then
        return
    fi

    incus project show "${REMOTE}:${INCUS_PROJECT}" >/dev/null 2>&1 ||
        die "project '${INCUS_PROJECT}' does not exist on remote '${REMOTE}'"
}

build() {
    variant "$1"

    local alias="garm-runner-$1"
    local repo_url="https://pkgs.zabbly.com/incus/${REPO_NAME}"

    if [[ -n "${APT_PROXY}" ]]; then
        # apt-cacher-ng's remap: it fetches, and caches, the https repo for us.
        repo_url="${APT_PROXY}/HTTPS///${repo_url#https://}"
    fi

    step "Image $1: incus ${REPO_NAME}, pool ${NESTED_POOL}, bridge ${NESTED_BRIDGE:-none}, ovn ${OVN}, ${RAMDISK_SIZE} ramdisk"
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
    # Written to a file and then run, rather than piped into bash -s: bash
    # reads a -s script from stdin, so any command in it that reads stdin
    # would swallow the rest of the script and the tail would silently not
    # run - which is how an image ends up published without its runner user.
    echo "${INSTALL_SCRIPT}" |
        sed -e "s|REPO_URL_PLACEHOLDER|${repo_url}|g" \
            -e "s|APT_PROXY_PLACEHOLDER|${APT_PROXY}|g" \
            -e "s|RAMDISK_SIZE_PLACEHOLDER|${RAMDISK_SIZE}|g" \
            -e "s|GO_VERSION_PLACEHOLDER|${GO_VERSION}|g" \
            -e "s|NESTED_POOL_PLACEHOLDER|${NESTED_POOL}|g" \
            -e "s|NESTED_BRIDGE_PLACEHOLDER|${NESTED_BRIDGE}|g" \
            -e "s|OVN_PLACEHOLDER|${OVN}|g" \
            -e "s|MODULE_URL_PLACEHOLDER|${MODULE_URL}|g" \
            -e "s|MODULE_REF_PLACEHOLDER|${MODULE_REF}|g" \
            -e "s|RUNNER_VERSION_PLACEHOLDER|${RUNNER_VERSION}|g" \
            -e "s|REGISTRY_DOMAIN_PLACEHOLDER|${REGISTRY_DOMAIN}|g" \
            -e "s|IMAGE_NAME_PLACEHOLDER|${alias}|g" |
        incus exec "${REMOTE}:${BUILDER}" -- bash -c 'cat >/tmp/install.sh'
    incus exec "${REMOTE}:${BUILDER}" -- bash /tmp/install.sh

    step "Stopping ${BUILDER}"
    incus stop "${REMOTE}:${BUILDER}"

    step "Publishing as ${alias}"
    incus image delete "${REMOTE}:${alias}" >/dev/null 2>&1 || true
    # The destination is spelled out: without it incus publishes to the
    # *default* remote, not the one the builder lives on, and the alias lookup
    # then fails against whatever project that other server happens to have.
    incus publish "${REMOTE}:${BUILDER}" "${REMOTE}:" \
        --alias "${alias}"

    step "Deleting ${BUILDER}"
    incus delete --force "${REMOTE}:${BUILDER}"

    step "Done: ${alias}"
}

name=""
all=""
while getopts ":n:ah" opt; do
    case "${opt}" in
        n) name="${OPTARG}" ;;
        a) all=1 ;;
        h)
            usage
            exit 0
            ;;
        :)
            die "-${OPTARG} needs a value"
            ;;
        *)
            usage >&2
            exit 1
            ;;
    esac
done

if [[ -n "${all}" ]]; then
    if [[ -n "${name}" ]]; then
        die "-a builds every variant, so -n does not apply"
    fi

    # Each variant is a process of its own: build() overwrites the globals
    # variant() sets, and a failed build must not leave the next one running
    # against half-substituted state.
    for name in "${IMAGES[@]}"; do
        step "===== ${name} ====="
        "${BASH_SOURCE[0]}" -n "${name}" ||
            die "image '${name}' failed, stopping; run -n to retry it alone"
    done

    step "Done: ${IMAGES[*]}"
    exit 0
fi

if [[ -z "${name}" ]]; then
    usage >&2
    exit 1
fi

check_project
build "${name}"
