#!/usr/bin/env bash
set -Eeuo pipefail

# Real dataplane smoke tests. Each side runs in its own Linux network namespace;
# success requires an actual packet to cross the encrypted/encapsulated tunnel.
TMP="$(mktemp -d)"
NS=(vpnui-wg-s vpnui-wg-c vpnui-ovpn-s vpnui-ovpn-c vpnui-gre-s vpnui-gre-c)
cleanup() {
  set +e
  for ns in "${NS[@]}"; do
    ip netns pids "$ns" 2>/dev/null | xargs -r kill
    ip netns del "$ns" 2>/dev/null
  done
  rm -rf "$TMP"
}
trap cleanup EXIT

need() { command -v "$1" >/dev/null 2>&1 || { echo "missing required command: $1" >&2; exit 1; }; }
for cmd in ip wg openvpn openssl ping; do need "$cmd"; done
for ns in "${NS[@]}"; do ip netns add "$ns"; done

make_veth_pair() {
  local left_ns="$1" right_ns="$2" left_name="$3" right_name="$4" left_ip="$5" right_ip="$6"
  ip link add "$left_name" type veth peer name "$right_name"
  ip link set "$left_name" netns "$left_ns"
  ip link set "$right_name" netns "$right_ns"
  ip -n "$left_ns" addr add "$left_ip/24" dev "$left_name"
  ip -n "$right_ns" addr add "$right_ip/24" dev "$right_name"
  ip -n "$left_ns" link set lo up
  ip -n "$right_ns" link set lo up
  ip -n "$left_ns" link set "$left_name" up
  ip -n "$right_ns" link set "$right_name" up
}

wait_for_ping() {
  local ns="$1" target="$2" label="$3"
  for _ in $(seq 1 30); do
    if ip netns exec "$ns" ping -n -c 1 -W 1 "$target" >/dev/null 2>&1; then
      echo "$label=PASS"
      return 0
    fi
    sleep 1
  done
  echo "$label=FAIL (no tunnel packet reached $target)" >&2
  return 1
}

echo "=== WireGuard kernel tunnel ==="
make_veth_pair vpnui-wg-s vpnui-wg-c wgout0 wgout1 192.0.2.1 192.0.2.2
wg genkey > "$TMP/wg-server.key"
wg genkey > "$TMP/wg-client.key"
wg pubkey < "$TMP/wg-server.key" > "$TMP/wg-server.pub"
wg pubkey < "$TMP/wg-client.key" > "$TMP/wg-client.pub"
ip -n vpnui-wg-s link add wg0 type wireguard
ip -n vpnui-wg-c link add wg0 type wireguard
ip -n vpnui-wg-s addr add 10.77.0.1/24 dev wg0
ip -n vpnui-wg-c addr add 10.77.0.2/24 dev wg0
ip netns exec vpnui-wg-s wg set wg0 private-key "$TMP/wg-server.key" listen-port 51820 peer "$(cat "$TMP/wg-client.pub")" allowed-ips 10.77.0.2/32
ip netns exec vpnui-wg-c wg set wg0 private-key "$TMP/wg-client.key" listen-port 51821 peer "$(cat "$TMP/wg-server.pub")" endpoint 192.0.2.1:51820 allowed-ips 10.77.0.1/32 persistent-keepalive 1
ip netns exec vpnui-wg-s wg set wg0 peer "$(cat "$TMP/wg-client.pub")" endpoint 192.0.2.2:51821 persistent-keepalive 1
ip -n vpnui-wg-s link set wg0 mtu 1380 up
ip -n vpnui-wg-c link set wg0 mtu 1380 up
ip -n vpnui-wg-s route add 10.77.0.2/32 dev wg0
ip -n vpnui-wg-c route add 10.77.0.1/32 dev wg0
wait_for_ping vpnui-wg-c 10.77.0.1 wireguard_handshake_and_ping
ip netns exec vpnui-wg-c wg show wg0 latest-handshakes | grep -Eq '[[:space:]][1-9][0-9]*$' || { echo "WireGuard handshake timestamp missing" >&2; exit 1; }

echo "=== OpenVPN UDP/TLS tunnel ==="
make_veth_pair vpnui-ovpn-s vpnui-ovpn-c ovpnout0 ovpnout1 198.51.100.1 198.51.100.2
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$TMP/ca.key" -out "$TMP/ca.crt" -subj "/CN=vpn-ui-ci-ca" -days 2 >/dev/null 2>&1
openssl req -newkey rsa:2048 -nodes -keyout "$TMP/server.key" -out "$TMP/server.csr" -subj "/CN=vpn-ui-ci-server" >/dev/null 2>&1
printf 'basicConstraints=CA:FALSE\nkeyUsage=digitalSignature,keyEncipherment\nextendedKeyUsage=serverAuth\n' > "$TMP/server.ext"
openssl x509 -req -in "$TMP/server.csr" -CA "$TMP/ca.crt" -CAkey "$TMP/ca.key" -CAcreateserial -out "$TMP/server.crt" -days 2 -extfile "$TMP/server.ext" >/dev/null 2>&1
openssl req -newkey rsa:2048 -nodes -keyout "$TMP/client.key" -out "$TMP/client.csr" -subj "/CN=vpn-ui-ci-client" >/dev/null 2>&1
printf 'basicConstraints=CA:FALSE\nkeyUsage=digitalSignature,keyEncipherment\nextendedKeyUsage=clientAuth\n' > "$TMP/client.ext"
openssl x509 -req -in "$TMP/client.csr" -CA "$TMP/ca.crt" -CAkey "$TMP/ca.key" -CAcreateserial -out "$TMP/client.crt" -days 2 -extfile "$TMP/client.ext" >/dev/null 2>&1
cat > "$TMP/server.conf" <<EOF
port 1194
proto udp
dev tun0
topology subnet
server 10.88.0.0 255.255.255.0
ca $TMP/ca.crt
cert $TMP/server.crt
key $TMP/server.key
dh none
tls-server
tls-version-min 1.2
data-ciphers AES-256-GCM
auth SHA256
keepalive 5 30
persist-key
persist-tun
explicit-exit-notify 1
verb 3
EOF
cat > "$TMP/client.conf" <<EOF
client
dev tun0
proto udp
remote 198.51.100.1 1194
resolv-retry infinite
nobind
persist-key
persist-tun
remote-cert-tls server
ca $TMP/ca.crt
cert $TMP/client.crt
key $TMP/client.key
tls-version-min 1.2
data-ciphers AES-256-GCM
auth SHA256
connect-retry 1 5
verb 3
EOF
ip netns exec vpnui-ovpn-s openvpn --config "$TMP/server.conf" --daemon --writepid "$TMP/server.pid" --log "$TMP/server.log"
ip netns exec vpnui-ovpn-c openvpn --config "$TMP/client.conf" --daemon --writepid "$TMP/client.pid" --log "$TMP/client.log"
wait_for_ping vpnui-ovpn-c 10.88.0.1 openvpn_udp_tls_and_ping
grep -Eq 'Initialization Sequence Completed' "$TMP/client.log" || { cat "$TMP/client.log"; echo "OpenVPN client did not complete initialization" >&2; exit 1; }

echo "=== GRE kernel tunnel ==="
make_veth_pair vpnui-gre-s vpnui-gre-c greout0 greout1 203.0.113.1 203.0.113.2
ip -n vpnui-gre-s tunnel add gre-ci0 mode gre local 203.0.113.1 remote 203.0.113.2 ttl 64
ip -n vpnui-gre-c tunnel add gre-ci0 mode gre local 203.0.113.2 remote 203.0.113.1 ttl 64
ip -n vpnui-gre-s addr add 10.99.0.1/30 dev gre-ci0
ip -n vpnui-gre-c addr add 10.99.0.2/30 dev gre-ci0
ip -n vpnui-gre-s link set gre-ci0 up
ip -n vpnui-gre-c link set gre-ci0 up
wait_for_ping vpnui-gre-c 10.99.0.1 gre_encapsulation_and_ping

echo "All real tunnel dataplane smoke tests passed."
