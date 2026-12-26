#!/bin/sh
# Installs the BertaDeploy CLI `berta` (and on Linux the server `berta-agent`) from the latest GitHub release, checking checksums.
#   curl -fsSL https://github.com/OWNER/bertadeploy/releases/latest/download/install.sh | sh
#   ... | sh -s berta-agent   only the agent    ... | sh -s berta   only the CLI
set -eu
REPO="${BERTA_REPO:-OWNER/bertadeploy}"   # set this to your fork once
dir="${BIN_DIR:-/usr/local/bin}"
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case $(uname -m) in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "unsupported CPU: $(uname -m)" >&2; exit 1 ;;
esac
bins="${1:-berta}"
[ $# -eq 0 ] && [ "$os" = linux ] && bins="berta-agent berta"
base="https://github.com/$REPO/releases/latest/download"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt"
for b in $bins; do
  f="${b}_${os}_${arch}"
  curl -fsSL "$base/$f" -o "$tmp/$f"
  if command -v sha256sum >/dev/null; then check="sha256sum -c -"; else check="shasum -a 256 -c -"; fi
  (cd "$tmp" && grep " $f\$" checksums.txt | $check >/dev/null) || { echo "checksum mismatch for $f" >&2; exit 1; }
  chmod +x "$tmp/$f"
  mkdir -p "$dir" 2>/dev/null || sudo mkdir -p "$dir"
  if [ -w "$dir" ]; then mv "$tmp/$f" "$dir/$b"; else sudo mv "$tmp/$f" "$dir/$b"; fi
  echo "installed $dir/$b"
done
