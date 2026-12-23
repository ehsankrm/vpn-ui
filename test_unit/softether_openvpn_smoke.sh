#!/usr/bin/env bash
set -euo pipefail

: "${VPNUI_SOFTETHER_VPNCMD:?set VPNUI_SOFTETHER_VPNCMD to the staged vpncmd wrapper}"
command -v openvpn >/dev/null
command -v unzip >/dev/null
command -v ping >/dev/null

tmp="$(mktemp -d)"
install_dir="$(dirname "$VPNUI_SOFTETHER_VPNCMD")"
user="vpnui-ci-$(date +%s)"
password="VpnUiCi-OpenVpn-91a7"
pid_file="$tmp/openvpn.pid"
log_file="$tmp/openvpn.log"
dhcp_client_started=false
cleanup() {
  status=$?
  if [[ "$status" -ne 0 ]]; then
    echo "SoftEther server diagnostics after OpenVPN smoke-test failure:" >&2
    echo "Install directory: $install_dir" >&2
    sudo find "$install_dir" -maxdepth 3 -type f -name '*.log' -print -exec tail -n 120 {} \; >&2 || true
    sudo ss -ltnup >&2 || true
    ps -ef | grep '[v]pnserver' >&2 || true
  fi
  if [[ "${dhcp_client_started:-false}" == true && -n "${tun_if:-}" ]]; then
    sudo dhclient -r "$tun_if" >/dev/null 2>&1 || true
  fi
  if [[ -s "$pid_file" ]]; then
    sudo kill "$(cat "$pid_file")" 2>/dev/null || true
  fi
  "$VPNUI_SOFTETHER_VPNCMD" localhost /SERVER /HUB:DEFAULT /CMD "UserDelete $user" >/dev/null 2>&1 || true
  rm -rf "$tmp"
  return "$status"
}
trap cleanup EXIT

# The preceding real-runtime adoption test opens many short-lived vpncmd
# administration sessions. SoftEther's listener DoS detector treats a burst
# of localhost sessions as hostile, so allow its connection-rate window to
# cool down before starting the independent OpenVPN smoke test.
sleep 5
run_vpncmd() {
  "$VPNUI_SOFTETHER_VPNCMD" "$@"
  # Each vpncmd process creates a fresh TLS administration connection.
  # Keep the test below the server's burst detector instead of disguising
  # a local test-induced connection flood as a TLS/protocol failure.
  sleep 1
}

# The current upstream SoftEther CLI exposes OpenVPN through ProtoOptionsSet
# and PortsUDPSet. SecureNAT gives the test client a deterministic private
# address without altering the CI host's default route.
run_vpncmd localhost /SERVER "/CMD:ProtoOptionsSet OpenVPN /NAME:Enabled /VALUE:True"
run_vpncmd localhost /SERVER "/CMD:PortsUDPSet 1194"
run_vpncmd localhost /SERVER /HUB:DEFAULT /CMD:SecureNatEnable
run_vpncmd localhost /SERVER /HUB:DEFAULT "/CMD:UserCreate $user /GROUP:none /REALNAME:none /NOTE:CI-OpenVPN-smoke-test"
run_vpncmd localhost /SERVER /HUB:DEFAULT "/CMD:UserPasswordSet $user /PASSWORD:$password"
# OpenVpnMakeConfig runs in the VPN Server process context. Its ZIP
# filename must be relative: an absolute path beginning with "/" is parsed
# by vpncmd as an option and rejected by SoftEther's command parser.
config_name="vpnui-openvpn-${user}.zip"
run_vpncmd localhost /SERVER "/CMD:OpenVpnMakeConfig $config_name"
config_zip="$install_dir/$config_name"
if [[ ! -f "$config_zip" ]]; then
  echo "SoftEther did not create the OpenVPN configuration archive: $config_zip" >&2
  ls -la "$install_dir" >&2
  exit 1
fi
unzip -q "$config_zip" -d "$tmp/config"
ovpn="$(find "$tmp/config" -type f -name '*.ovpn' -print -quit)"
if [[ -z "$ovpn" ]]; then
  echo "SoftEther did not export an OpenVPN client profile" >&2
  find "$tmp/config" -maxdepth 3 -type f -print >&2
  exit 1
fi
sed -i -E 's/^remote[[:space:]]+[^[:space:]]+[[:space:]]+[0-9]+.*/remote 127.0.0.1 1194/' "$ovpn"
if ! grep -q '^remote 127\.0\.0\.1 1194' "$ovpn"; then
  echo "Could not rewrite the exported OpenVPN remote endpoint" >&2
  grep -n '^remote' "$ovpn" >&2 || true
  exit 1
fi
printf '%s\n%s\n' "$user" "$password" > "$tmp/auth.txt"
chmod 600 "$tmp/auth.txt"

# route-nopull prevents the test tunnel from replacing the GitHub runner's
# default route. The tunnel interface and its SecureNAT gateway remain usable.
# The exported profile already declares "dev tun". Do not override it with an
# arbitrary device name: OpenVPN interprets --dev as a device type (tun/tap),
# not an interface name. SoftEther also pushes a Windows-only option that
# Linux OpenVPN must ignore.
sudo openvpn --config "$ovpn" --auth-user-pass "$tmp/auth.txt" --route-nopull \
  --pull-filter ignore "block-outside-dns" --data-ciphers AES-128-CBC:AES-256-CBC \
  --data-ciphers-fallback AES-128-CBC --connect-timeout 10 --connect-retry-max 1 \
  --verb 3 --log "$log_file" --writepid "$pid_file" --daemon

connected=false
for _ in $(seq 1 30); do
  # OpenVPN is launched through sudo and creates this log as root; read it with the same privilege.
  if sudo grep -q 'Initialization Sequence Completed' "$log_file" 2>/dev/null; then
    connected=true
    break
  fi
  if [[ -s "$pid_file" ]] && ! sudo kill -0 "$(cat "$pid_file")" 2>/dev/null; then
    break
  fi
  sleep 1
done
if [[ "$connected" != true ]]; then
  echo "SoftEther OpenVPN client did not complete its handshake" >&2
  echo "Exported profile transport and endpoint:" >&2
  grep -E '^(proto|remote|dev|cipher|data-ciphers|auth) ' "$ovpn" >&2 || true
  echo "OpenVPN client log (read as root because the daemon creates it):" >&2
  sudo cat "$log_file" >&2 || true
  echo "SoftEther UDP listener state:" >&2
  sudo ss -lunp >&2 || true
  exit 1
fi
tun_if="$(ip -o link show | awk -F': ' '{name=$2; sub(/@.*/, "", name); if (name ~ /^(tun|tap)[0-9]+$/) {print name; exit}}' )"
if [[ -z "$tun_if" ]]; then
  echo "OpenVPN connected but did not create a TUN/TAP interface" >&2
  ip -brief link >&2 || true
  sudo cat "$log_file" >&2 || true
  exit 1
fi
# SoftEther exports either a routed TUN or bridged TAP profile. TUN gets its
# SecureNAT address from OpenVPN's pushed ifconfig; TAP needs DHCP on Linux.
if grep -Eq '^dev[[:space:]]+tap([0-9]+)?([[:space:]]|$)' "$ovpn"; then
  sudo dhclient -1 -v "$tun_if"
  dhcp_client_started=true
elif ! grep -Eq '^dev[[:space:]]+tun([0-9]+)?([[:space:]]|$)' "$ovpn"; then
  echo "Unsupported OpenVPN device type in exported profile" >&2
  grep -n '^dev' "$ovpn" >&2 || true
  exit 1
fi
tun_ip=""
for _ in $(seq 1 10); do
  tun_ip="$(ip -o -4 addr show dev "$tun_if" | awk '$4 ~ /^192\.168\.30\./ {print $4; exit}')"
  [[ -n "$tun_ip" ]] && break
  sleep 1
done
if [[ -z "$tun_ip" ]]; then
  echo "OpenVPN connected but SoftEther SecureNAT did not assign a 192.168.30.x address" >&2
  ip -brief -4 addr >&2 || true
  sudo cat "$log_file" >&2 || true
  exit 1
fi
ip -4 addr show dev "$tun_if" | grep -E 'inet 192\.168\.30\.'
ping -I "$tun_if" -c 3 -W 2 192.168.30.1
echo "SoftEther OpenVPN client handshake and SecureNAT gateway reachability passed"
