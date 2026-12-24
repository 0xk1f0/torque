#!/usr/bin/env bash
set -euo pipefail

# ABOUTME: Build a Debian (.deb) package for torque from a compiled binary.
# ABOUTME: Targets Debian 13 "trixie" (amd64 / arm64 / armhf).
# ABOUTME: Ships /usr/bin/torque, a systemd unit (lib/systemd/system/torque.service),
# ABOUTME: /etc/default/torque as a conffile, and a postinst that creates the
# ABOUTME: 'torque' runtime user. Declares libopus0 + libasound2 as deps.
#
# usage: package-deb.sh <binary> <deb-arch> <version> [outdir]
#   <binary>   path to the compiled torque binary
#   <deb-arch> Debian architecture: amd64 | arm64 | armhf
#   <version>  source version (git describe / tag); sanitized into a valid
#              Debian version
#   [outdir]   where to write torque_<version>_<arch>.deb (default: dist)

bin=${1:?usage: package-deb.sh <binary> <arch> <version> [outdir]}
arch=${2:?missing Debian architecture}
version=${3:?missing version}
outdir=${4:-dist}

# Repo layout the packaging relies on (run from the repository root, as the
# workflow does; fall back to the script's own directory otherwise).
if ! root=$(git rev-parse --show-toplevel 2>/dev/null); then
  root=$(cd "$(dirname "$0")/.." && pwd)
fi
service="$root/scripts/systemd/torque.package.service"
envfile="$root/scripts/systemd/torque.env"
[ -f "$service" ] || { echo "error: systemd unit not found: $service" >&2; exit 1; }
[ -f "$envfile" ] || { echo "error: env file not found: $envfile" >&2; exit 1; }

[ -f "$bin" ] || { echo "error: binary not found: $bin" >&2; exit 1; }
case "$arch" in
  amd64|arm64|armhf) ;;
  *) echo "error: unsupported Debian arch: $arch (want amd64|arm64|armhf)" >&2; exit 1 ;;
esac

# Debian versions must start with a digit and use only [0-9A-Za-z.+~-].
# Strip a leading 'v', map anything else invalid to '-', and if the result
# still doesn't start with a digit, fall back to a date-stamped snapshot.
debver=$(printf '%s' "$version" | sed -E 's/^[vV]//; s/[^0-9A-Za-z.+~-]/-/g')
if ! printf '%s' "$debver" | grep -Eq '^[0-9]'; then
  debver="0~snapshot-$(date -u +%Y%m%d%H%M%S)"
fi

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT

install -Dm755 "$bin" "$stage/usr/bin/torque"
install -Dm644 "$service" "$stage/lib/systemd/system/torque.service"
install -Dm640 "$envfile" "$stage/etc/default/torque"
mkdir -p "$stage/DEBIAN"

cat > "$stage/DEBIAN/control" <<EOF
Package: torque
Version: $debver
Section: sound
Priority: optional
Architecture: $arch
Depends: libopus0, libasound2
Maintainer: 0xk1f0 <0xk1f0@users.noreply.github.com>
Description: Encrypted Sendspin client (torque)
 A Go client for the Sendspin Protocol: a Noise-encrypted player that
 connects to a Sendspin server and plays synchronized audio.
EOF

# /etc/default/torque ships as a conffile so upgrades keep user edits.
echo "/etc/default/torque" > "$stage/DEBIAN/conffiles"

# postinst creates the unprivileged 'torque' system user the unit runs as,
# pre-creates its persistent state dir (owned torque:audio), and tells systemd
# a new unit is available (the service is NOT auto-enabled).
cat > "$stage/DEBIAN/postinst" <<'EOF'
#!/bin/sh
set -e
if [ "$1" = configure ]; then
  if ! getent passwd torque >/dev/null 2>&1; then
    useradd --system --no-create-home --home-dir /var/lib/torque \
      --shell /usr/sbin/nologin torque 2>/dev/null || true
  fi
  # State dir the unit's --identity/HOME point at (kitchen-sink: also created
  # by StateDirectory= on start, but pre-creating it makes it writable even
  # before the first run and safe for manual runs as the torque user).
  install -d -o torque -g audio -m 0750 /var/lib/torque 2>/dev/null || true
  # audio group exists on Debian by default; Group=audio in the unit handles it.
  if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload >/dev/null 2>&1 || true
  fi
fi
exit 0
EOF

cat > "$stage/DEBIAN/prerm" <<'EOF'
#!/bin/sh
set -e
# Stop/disable only if the unit exists and is active: never fail removal on
# systems without systemd or where the unit was never started.
if [ "$1" = remove ] || [ "$1" = deconfigure ]; then
  if command -v systemctl >/dev/null 2>&1; then
    systemctl stop torque.service >/dev/null 2>&1 || true
    systemctl disable torque.service >/dev/null 2>&1 || true
  fi
fi
exit 0
EOF

cat > "$stage/DEBIAN/postrm" <<'EOF'
#!/bin/sh
set -e
if [ "$1" = purge ] || [ "$1" = remove ]; then
  # Only forget the unit if we are fully removing (not upgrading).
  if command -v systemctl >/dev/null 2>&1; then
    systemctl daemon-reload >/dev/null 2>&1 || true
  fi
fi
exit 0
EOF

# Maintainer scripts must be executable for dpkg-deb.
chmod 0755 "$stage/DEBIAN/postinst" "$stage/DEBIAN/prerm" "$stage/DEBIAN/postrm"

mkdir -p "$outdir"
out="$outdir/torque_${debver}_${arch}.deb"
dpkg-deb --build --root-owner-group "$stage" "$out" >/dev/null
echo "built $out"
