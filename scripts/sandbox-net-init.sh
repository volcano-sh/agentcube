#!/bin/sh
#
# Copyright The Volcano Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -eu

SANDBOX_CIDR="172.20.0.0/20"
VETH_PREFIX="veth-"
NAMESPACE_PREFIX="netns-"
NAMESPACE_VETH_NAME="veth"
TAP_NAME="tap"
SLOT_COUNT="64"
VETH_IP_PREFIX="172.20.0."
VETH_IP_START="10"
HOST_LINK_IP_PREFIX="169.254.100."
HOST_LINK_IP_START="1"
HOST_MAC_PREFIX="02:42:ac:15:00"
VM_MAC="02:42:ac:14:00:0a"
MANAGER_UID="10001"
PROXY_UID="10002"
HEALTH_PORT="49983"
STATE_FILE="/var/lib/sandbox-pool/sandbox-net-state.json"
MANAGER_GID="10001"
VM_IP="10.0.0.2"
VM_GATEWAY_IP="10.0.0.1"

usage() {
  cat <<'EOF'
Usage: sandbox-net-init.sh [OPTIONS]

Options (all values have defaults):
  --sandbox-cidr CIDR              Firewall/NAT range; align with slot IPs
  --veth-prefix PREFIX             Host veth interface prefix
  --namespace-prefix PREFIX        Network namespace prefix
  --namespace-veth-name NAME       Veth interface name inside each namespace
  --tap-name NAME                  Tap interface name inside each namespace
  --slot-count COUNT               Number of network slots
  --veth-ip-prefix PREFIX          Three-octet prefix for slot veth IPs
  --veth-ip-start OCTET            First slot veth IP's final octet
  --host-link-ip-prefix PREFIX     Three-octet prefix for host link IPs
  --host-link-ip-start OCTET       First host link IP's final octet
  --host-mac-prefix PREFIX         First five octets of host veth MAC
  --vm-mac MAC                     Shared VM/tap MAC stored in slot state
  --manager-uid UID                UID allowed to access the health port
  --proxy-uid UID                  UID allowed to access sandbox TCP ports
  --health-port PORT               Manager health-check TCP port
  --manager-gid GID                Group allowed to update the state file
  --state-file PATH                Initial route-state file path
  --vm-ip IPv4                     Shared guest IPv4 address
  --vm-gateway-ip IPv4             Shared guest gateway IPv4 address
  --help                           Show this help

Options accept either "--option value" or "--option=value".
EOF
}

fail() {
  printf 'sandbox-net-init: %s\n' "$*" >&2
  exit 2
}

set_option() {
  option=$1
  value=$2
  [ -n "$value" ] || fail "$option requires a value"

  case "$option" in
    --sandbox-cidr) SANDBOX_CIDR=$value ;;
    --veth-prefix) VETH_PREFIX=$value ;;
    --namespace-prefix) NAMESPACE_PREFIX=$value ;;
    --namespace-veth-name) NAMESPACE_VETH_NAME=$value ;;
    --tap-name) TAP_NAME=$value ;;
    --slot-count) SLOT_COUNT=$value ;;
    --veth-ip-prefix) VETH_IP_PREFIX=$value ;;
    --veth-ip-start) VETH_IP_START=$value ;;
    --host-link-ip-prefix) HOST_LINK_IP_PREFIX=$value ;;
    --host-link-ip-start) HOST_LINK_IP_START=$value ;;
    --host-mac-prefix) HOST_MAC_PREFIX=$value ;;
    --vm-mac) VM_MAC=$value ;;
    --manager-uid) MANAGER_UID=$value ;;
    --proxy-uid) PROXY_UID=$value ;;
    --health-port) HEALTH_PORT=$value ;;
    --manager-gid) MANAGER_GID=$value ;;
    --state-file) STATE_FILE=$value ;;
    --vm-ip) VM_IP=$value ;;
    --vm-gateway-ip) VM_GATEWAY_IP=$value ;;
    *) fail "unknown option: $option" ;;
  esac
}

is_uint() {
  case "$1" in
    ''|*[!0-9]*) return 1 ;;
  esac
  case "$1" in
    0|[1-9]|[1-9][0-9]*) return 0 ;;
    *) return 1 ;;
  esac
}

in_range() {
  is_uint "$1" || return 1
  awk -v value="$1" -v min="$2" -v max="$3" \
    'BEGIN { exit !(value >= min && value <= max) }'
}

valid_ipv4() {
  printf '%s\n' "$1" | awk -F. '
    NF != 4 { exit 1 }
    {
      for (i = 1; i <= 4; i++) {
        if ($i !~ /^[0-9]+$/ || $i > 255) exit 1
      }
    }
  '
}

valid_mac_prefix() {
  printf '%s\n' "$1" | awk -F: '
    NF != 5 { exit 1 }
    {
      for (i = 1; i <= 5; i++) {
        if ($i !~ /^[[:xdigit:]][[:xdigit:]]$/) exit 1
      }
    }
  '
}

valid_mac() {
  printf '%s\n' "$1" | awk -F: '
    NF != 6 { exit 1 }
    {
      for (i = 1; i <= 6; i++) {
        if ($i !~ /^[[:xdigit:]][[:xdigit:]]$/) exit 1
      }
    }
  '
}

valid_interface_name() {
  printf '%s\n' "$1" | awk '
    length($0) > 0 && length($0) <= 15 && $0 ~ /^[A-Za-z0-9_.-]+$/ { valid = 1 }
    END { if (!valid) exit 1 }
  '
}

valid_namespace_name() {
  printf '%s\n' "$1" | awk '
    length($0) > 0 && length($0) <= 200 && $0 ~ /^[A-Za-z0-9_.-]+$/ { valid = 1 }
    END { if (!valid) exit 1 }
  '
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --help)
      usage
      exit 0
      ;;
    --*=*)
      option=${1%%=*}
      value=${1#*=}
      set_option "$option" "$value"
      shift
      ;;
    --*)
      [ "$#" -ge 2 ] || fail "$1 requires a value"
      set_option "$1" "$2"
      shift 2
      ;;
    *)
      fail "unexpected argument: $1"
      ;;
  esac
done

case "$SANDBOX_CIDR" in
  */*) ;;
  *) fail "sandbox CIDR must include a prefix length: $SANDBOX_CIDR" ;;
esac
CIDR_IP=${SANDBOX_CIDR%/*}
CIDR_PREFIX=${SANDBOX_CIDR#*/}
valid_ipv4 "$CIDR_IP" || fail "invalid sandbox CIDR address: $CIDR_IP"
in_range "$CIDR_PREFIX" 0 32 || fail "invalid sandbox CIDR prefix: $CIDR_PREFIX"

valid_ipv4 "$VM_IP" || fail "invalid VM IPv4 address: $VM_IP"
valid_ipv4 "$VM_GATEWAY_IP" || fail "invalid VM gateway IPv4 address: $VM_GATEWAY_IP"
case "$VETH_IP_PREFIX" in
  *.) valid_ipv4 "${VETH_IP_PREFIX}0" || fail "invalid veth IP prefix: $VETH_IP_PREFIX" ;;
  *) fail "veth IP prefix must contain three octets and end in a dot" ;;
esac
case "$HOST_LINK_IP_PREFIX" in
  *.) valid_ipv4 "${HOST_LINK_IP_PREFIX}0" || fail "invalid host link IP prefix: $HOST_LINK_IP_PREFIX" ;;
  *) fail "host link IP prefix must contain three octets and end in a dot" ;;
esac
valid_mac_prefix "$HOST_MAC_PREFIX" || fail "invalid host MAC prefix: $HOST_MAC_PREFIX"
valid_mac "$VM_MAC" || fail "invalid VM MAC: $VM_MAC"

in_range "$SLOT_COUNT" 1 245 || fail "slot count must be between 1 and 245"
in_range "$VETH_IP_START" 1 255 || fail "veth IP start must be between 1 and 255"
in_range "$HOST_LINK_IP_START" 1 255 || fail "host link IP start must be between 1 and 255"
[ "$((VETH_IP_START + SLOT_COUNT - 1))" -le 255 ] ||
  fail "veth IP range exceeds the final IPv4 octet"
[ "$((HOST_LINK_IP_START + SLOT_COUNT - 1))" -le 255 ] ||
  fail "host link IP range exceeds the final IPv4 octet"
in_range "$MANAGER_UID" 0 2147483647 || fail "invalid manager UID: $MANAGER_UID"
in_range "$PROXY_UID" 0 2147483647 || fail "invalid proxy UID: $PROXY_UID"
in_range "$MANAGER_GID" 0 2147483647 || fail "invalid manager GID: $MANAGER_GID"
in_range "$HEALTH_PORT" 1 65535 || fail "invalid health port: $HEALTH_PORT"
valid_interface_name "${VETH_PREFIX}$((SLOT_COUNT - 1))" ||
  fail "host veth prefix produces an invalid interface name"
valid_interface_name "$NAMESPACE_VETH_NAME" || fail "invalid namespace veth name"
valid_interface_name "$TAP_NAME" || fail "invalid tap name"
case "$STATE_FILE" in
  /*) ;;
  *) fail "state file path must be absolute" ;;
esac
valid_namespace_name "${NAMESPACE_PREFIX}0" ||
  fail "namespace prefix contains characters that cannot be written to JSON"

normalize_state_macs() {
  STATE_TMP="${STATE_FILE}.tmp.$$"
  trap 'rm -f "$STATE_TMP"' 0 HUP INT TERM
  umask 077
  if ! sed \
    -e "s/\\(\"mac\"[[:space:]]*:[[:space:]]*\\)\"[^\"]*\"/\\1\"$VM_MAC\"/g" \
    -e "s/\\(\"mac\"[[:space:]]*:[[:space:]]*\\)null/\\1\"$VM_MAC\"/g" \
    "$STATE_FILE" > "$STATE_TMP"; then
    rm -f "$STATE_TMP"
    fail "could not normalize MAC addresses in state file $STATE_FILE"
  fi
  if ! cmp -s "$STATE_TMP" "$STATE_FILE"; then
    if ! chown "0:${MANAGER_GID}" "$STATE_TMP" || ! chmod 0664 "$STATE_TMP"; then
      rm -f "$STATE_TMP"
      fail "could not set permissions on updated state file"
    fi
    if ! mv -f "$STATE_TMP" "$STATE_FILE"; then
      rm -f "$STATE_TMP"
      fail "could not update state file $STATE_FILE"
    fi
  else
    rm -f "$STATE_TMP"
  fi
}

i=0
while [ "$i" -lt "$SLOT_COUNT" ]; do
  slot=$((VETH_IP_START + i))
  host_link_slot=$((HOST_LINK_IP_START + i))
  NS="${NAMESPACE_PREFIX}${i}"
  VETH_HOST="${VETH_PREFIX}${i}"
  VETH_IP="${VETH_IP_PREFIX}${slot}"
  HOST_IP="${HOST_LINK_IP_PREFIX}${host_link_slot}"
  HOST_MAC=$(printf '%s:%02x' "$HOST_MAC_PREFIX" "$i")

  if ! ip netns list | awk '{print $1}' | grep -Fxq "$NS"; then
    ip netns add "$NS"
  fi

  if ip link show "$VETH_HOST" >/dev/null 2>&1; then
    if ! ip netns exec "$NS" ip link show "$NAMESPACE_VETH_NAME" >/dev/null 2>&1; then
      ip link delete "$VETH_HOST"
      ip link add "$VETH_HOST" type veth peer name "$NAMESPACE_VETH_NAME" netns "$NS"
    fi
  else
    ip link add "$VETH_HOST" type veth peer name "$NAMESPACE_VETH_NAME" netns "$NS"
  fi

  ip link set "$VETH_HOST" address "$HOST_MAC"
  ip address replace "${HOST_IP}/32" dev "$VETH_HOST"
  ip link set "$VETH_HOST" up
  ip route replace "${VETH_IP}/32" dev "$VETH_HOST" src "$HOST_IP"
  ip neigh replace "$VETH_IP" lladdr "$VM_MAC" nud permanent dev "$VETH_HOST"

  if ! ip netns exec "$NS" ip link show "$TAP_NAME" >/dev/null 2>&1; then
    ip netns exec "$NS" ip tuntap add dev "$TAP_NAME" mode tap
  fi
  ip netns exec "$NS" ip link set "$NAMESPACE_VETH_NAME" address "$VM_MAC"
  ip netns exec "$NS" ip link set "$TAP_NAME" address "$VM_MAC"
  ip netns exec "$NS" ip link set "$NAMESPACE_VETH_NAME" up
  ip netns exec "$NS" ip link set "$TAP_NAME" up

  ip netns exec "$NS" tc qdisc replace dev "$NAMESPACE_VETH_NAME" clsact
  ip netns exec "$NS" tc filter replace dev "$NAMESPACE_VETH_NAME" ingress protocol ip pref 10 flower dst_ip "$VETH_IP" \
    action pedit ex munge ip src set "$VM_GATEWAY_IP" munge ip dst set "$VM_IP" pipe \
    action csum ip4h tcp udp pipe \
    action mirred egress redirect dev "$TAP_NAME"

  ip netns exec "$NS" tc qdisc replace dev "$TAP_NAME" clsact
  ip netns exec "$NS" tc filter replace dev "$TAP_NAME" ingress protocol ip pref 10 flower src_ip "$VM_IP" dst_ip "$VM_GATEWAY_IP" \
    action pedit ex munge eth dst set "$HOST_MAC" munge ip src set "$VETH_IP" munge ip dst set "$HOST_IP" pipe \
    action csum ip4h tcp udp pipe \
    action mirred egress redirect dev "$NAMESPACE_VETH_NAME"
  ip netns exec "$NS" tc filter replace dev "$TAP_NAME" ingress protocol ip pref 20 flower src_ip "$VM_IP" \
    action pedit ex munge eth dst set "$HOST_MAC" munge ip src set "$VETH_IP" pipe \
    action csum ip4h tcp udp pipe \
    action mirred egress redirect dev "$NAMESPACE_VETH_NAME"

  i=$((i + 1))
done

sysctl -w net.ipv4.ip_forward=1
sysctl -w net.ipv4.conf.all.rp_filter=2
sysctl -w net.ipv4.conf.default.rp_filter=2

iptables -N SANDBOX_FORWARD 2>/dev/null || iptables -F SANDBOX_FORWARD
iptables -A SANDBOX_FORWARD -i "${VETH_PREFIX}+" -o "${VETH_PREFIX}+" -j DROP
iptables -A SANDBOX_FORWARD -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A SANDBOX_FORWARD -i "${VETH_PREFIX}+" ! -o "${VETH_PREFIX}+" -j ACCEPT
iptables -A SANDBOX_FORWARD ! -i "${VETH_PREFIX}+" -d "$SANDBOX_CIDR" -j DROP
iptables -C FORWARD -j SANDBOX_FORWARD 2>/dev/null || iptables -I FORWARD 1 -j SANDBOX_FORWARD

iptables -t nat -C POSTROUTING -s "$SANDBOX_CIDR" ! -o "${VETH_PREFIX}+" -j MASQUERADE 2>/dev/null || \
  iptables -t nat -A POSTROUTING -s "$SANDBOX_CIDR" ! -o "${VETH_PREFIX}+" -j MASQUERADE

iptables -N SANDBOX_OUTPUT 2>/dev/null || iptables -F SANDBOX_OUTPUT
iptables -A SANDBOX_OUTPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A SANDBOX_OUTPUT -d "$SANDBOX_CIDR" -p tcp --dport "$HEALTH_PORT" \
  -m owner --uid-owner "$MANAGER_UID" -j ACCEPT
iptables -A SANDBOX_OUTPUT -d "$SANDBOX_CIDR" -p tcp \
  -m owner --uid-owner "$PROXY_UID" -j ACCEPT
iptables -A SANDBOX_OUTPUT -d "$SANDBOX_CIDR" -j DROP
iptables -C OUTPUT -d "$SANDBOX_CIDR" -j SANDBOX_OUTPUT 2>/dev/null || \
  iptables -I OUTPUT 1 -d "$SANDBOX_CIDR" -j SANDBOX_OUTPUT

STATE_DIR=${STATE_FILE%/*}
[ -n "$STATE_DIR" ] || STATE_DIR="/"
mkdir -p "$STATE_DIR"
chown "0:${MANAGER_GID}" "$STATE_DIR"
chmod 0775 "$STATE_DIR"

if [ -e "$STATE_FILE" ]; then
  normalize_state_macs
  chown "0:${MANAGER_GID}" "$STATE_FILE"
  chmod 0664 "$STATE_FILE"
  printf 'sandbox-net-init: preserving existing slot claims and normalizing MACs in %s\n' "$STATE_FILE"
  exit 0
fi

STATE_TMP="${STATE_FILE}.tmp.$$"
trap 'rm -f "$STATE_TMP"' 0 HUP INT TERM
umask 077
{
  printf '{\n  "slots": [\n'
  i=0
  while [ "$i" -lt "$SLOT_COUNT" ]; do
    slot=$((VETH_IP_START + i))
    NS="${NAMESPACE_PREFIX}${i}"
    VETH_HOST="${VETH_PREFIX}${i}"
    VETH_IP="${VETH_IP_PREFIX}${slot}"
    if [ "$i" -gt 0 ]; then
      printf ',\n'
    fi
    printf '    {"slot":%s,"netns":"%s","veth_name":"%s","veth_ip":"%s","vm_port":"","sandbox_id":null,"vm_ip":null,"mac":"%s","status":"free","created_at":"","updated_at":"","last_heartbeat":""}' \
      "$i" "$NS" "$VETH_HOST" "$VETH_IP" "$VM_MAC"
    i=$((i + 1))
  done
  printf '\n  ]\n}\n'
} > "$STATE_TMP"
chown "0:${MANAGER_GID}" "$STATE_TMP"
chmod 0664 "$STATE_TMP"

if ! ln "$STATE_TMP" "$STATE_FILE" 2>/dev/null; then
  if [ -e "$STATE_FILE" ]; then
    chown "0:${MANAGER_GID}" "$STATE_FILE"
    chmod 0664 "$STATE_FILE"
    printf 'sandbox-net-init: preserving state file created concurrently at %s\n' "$STATE_FILE"
  else
    rm -f "$STATE_TMP"
    fail "could not initialize state file $STATE_FILE"
  fi
else
  printf 'sandbox-net-init: initialized %s with %s free slots\n' "$STATE_FILE" "$SLOT_COUNT"
fi
rm -f "$STATE_TMP"
