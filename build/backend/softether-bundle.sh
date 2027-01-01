#!/usr/bin/env bash
# Builds SoftEther VPN Server 5.2.5192 (vpnserver, vpncmd, hamcore.se2, and its
# built shared libraries) and packs them into backend/bin/<arch>/softether-bundle.tgz
# rooted at usr/local/vpnserver/ so the panel embeds it via //go:embed all:bin and
# can install/re-run setup 100% offline (even with VPNUI_OFFLINE=1).
set -euo pipefail

ARCH="${1:-$(uname -m)}"
case "$ARCH" in
  amd64|x86_64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *)
    echo "Unsupported architecture for SoftEther bundle: $ARCH" >&2
    exit 1
    ;;
esac

REPO_ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
OUT_DIR="$REPO_ROOT/backend/bin/$ARCH"
OUT_TGZ="$OUT_DIR/softether-bundle.tgz"
mkdir -p "$OUT_DIR"

if [ -s "$OUT_TGZ" ] && [ "${FORCE_SOFTETHER_BUILD:-0}" != "1" ]; then
  echo "SoftEther bundle already exists: $OUT_TGZ"
  exit 0
fi

# Ensure build prerequisites are available when running on Debian/Ubuntu CI.
if command -v apt-get >/dev/null 2>&1; then
  MISSING=()
  for tool in cmake gcc g++ make pkgconf curl file; do
    command -v "$tool" >/dev/null 2>&1 || MISSING+=("$tool")
  done
  if [ "${#MISSING[@]}" -gt 0 ] || [ ! -f /usr/include/openssl/ssl.h ] || [ ! -f /usr/include/zlib.h ] || [ ! -f /usr/include/sodium.h ] || [ ! -f /usr/include/readline/readline.h ] || [ ! -f /usr/include/curses.h ]; then
    sudo apt-get update
    sudo apt-get install -y --no-install-recommends \
      cmake gcc g++ make pkgconf \
      libncurses5-dev libssl-dev libsodium-dev libreadline-dev zlib1g-dev \
      xz-utils curl file
  fi
fi

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

SE_URL="https://github.com/SoftEtherVPN/SoftEtherVPN/releases/download/5.2.5192/SoftEtherVPN-5.2.5192.tar.xz"
SE_SHA="2f0c529afbc6d2327a5be43d7a0efdbdb913f90c8eaa05d813bec8f0191523a0"
OQS_COMMIT="f076e91faab88871ff1973db0287cc6e4b94c4b0"
OQS_SHA="dd9ef7c405960915b15e13b0513d66072470b5e9845daf3938b1fc6ebca38ac3"

echo "Downloading SoftEtherVPN 5.2.5192..."
curl -fSL --retry 5 --retry-delay 3 -o "$WORK_DIR/SoftEtherVPN-5.2.5192.tar.xz" "$SE_URL"
echo "$SE_SHA  $WORK_DIR/SoftEtherVPN-5.2.5192.tar.xz" | sha256sum -c -
mkdir -p "$WORK_DIR/src"
tar -xJf "$WORK_DIR/SoftEtherVPN-5.2.5192.tar.xz" -C "$WORK_DIR/src" --strip-components=1

# Replace bundled oqs-provider with pinned compatible 0.10.0 commit (same as softether-build.yml).
curl -fSL --retry 5 --retry-delay 3 -o "$WORK_DIR/oqs-provider.tar.gz" "https://github.com/open-quantum-safe/oqs-provider/archive/${OQS_COMMIT}.tar.gz"
echo "$OQS_SHA  $WORK_DIR/oqs-provider.tar.gz" | sha256sum -c -
rm -rf "$WORK_DIR/src/src/Mayaqua/3rdparty/oqs-provider"
mkdir -p "$WORK_DIR/src/src/Mayaqua/3rdparty/oqs-provider"
tar -xzf "$WORK_DIR/oqs-provider.tar.gz" -C "$WORK_DIR/src/src/Mayaqua/3rdparty/oqs-provider" --strip-components=1

echo "Building SoftEtherVPN 5.2.5192 for $ARCH..."
cmake -S "$WORK_DIR/src" -B "$WORK_DIR/build" -DCMAKE_BUILD_TYPE=Release
cmake --build "$WORK_DIR/build" --target vpnserver vpncmd hamcore-archive-build -j"$(nproc)"

STAGE_ROOT="$WORK_DIR/stage/usr/local/vpnserver"
mkdir -p "$STAGE_ROOT/lib"
for f in vpnserver vpncmd hamcore.se2; do
  src_f="$WORK_DIR/build/$f"
  test -f "$src_f" && test ! -L "$src_f" && test -s "$src_f"
  cp -a "$src_f" "$STAGE_ROOT/"
done
chmod 755 "$STAGE_ROOT/vpnserver" "$STAGE_ROOT/vpncmd"
chmod 644 "$STAGE_ROOT/hamcore.se2"

mapfile -t SO_FILES < <(find "$WORK_DIR/build" -type f \( -name '*.so' -o -name '*.so.*' \) | sort)
for sf in "${SO_FILES[@]}"; do
  cp -a "$sf" "$STAGE_ROOT/lib/"
done

# Sanity check dynamic linking from staged tree
LD_LIBRARY_PATH="$STAGE_ROOT/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}" ldd "$STAGE_ROOT/vpnserver" | tee "$WORK_DIR/ldd.txt"
if grep -qi "not found" "$WORK_DIR/ldd.txt"; then
  echo "ERROR: missing shared library detected in staged SoftEther vpnserver" >&2
  exit 1
fi

tar -C "$WORK_DIR/stage" -czf "$OUT_TGZ" usr/local/vpnserver
echo "Created offline SoftEther bundle: $OUT_TGZ ($(du -h "$OUT_TGZ" | cut -f1))"
