#!/usr/bin/env bash
# Builds the Linux Flatpak bundle for this machine's architecture:
#   KY_BRAND=ky|krotri scripts/flatpak.sh OUTPUT.flatpak   (default ky)
# Needs flatpak-builder and, from Flathub, org.kde.Platform and org.kde.Sdk 6.11 and
# org.freedesktop.Sdk.Extension.golang. FLATPAK_BUILDER names another builder command,
# BUILD_DIR where the build tree, state and repo go.
set -euo pipefail
brand=${KY_BRAND:-ky}
out=$(realpath -m "${1:?usage: KY_BRAND=ky|krotri scripts/flatpak.sh OUTPUT.flatpak}")
cd "$(dirname "$0")/.."
dir=linux/packaging/flatpak
manifest=$dir/com.kysecurity.drive.yml
names=$(python3 -Ic 'import json, sys; a = json.load(open(sys.argv[1]))[sys.argv[2]]; print(a["id"], a["app"], a["core"])' linux/packaging/apps.json "$brand") \
  || { echo "KY_BRAND must be ky or krotri, not '$brand'" >&2; exit 2; }
read -r id app core <<<"$names"
if [ "$brand" = krotri ]; then
  # The same manifest with Krotri Drive's ID, folders, program names and switches, beside the original for its relative paths.
  krotri=$dir/.krotri.yml
  trap 'rm -f "$krotri"' EXIT
  sed -e "s/com\.kysecurity\.drive/$id/" -e 's|~/KyDrive|~/Krotri Drive|' -e 's/-DKY_BRAND=ky/-DKY_BRAND=krotri/' \
    -e 's/go build -tags=httpsonly /go build -tags=krotri,httpsonly /' \
    -e "s/^command: .*/command: $app/" -e "s|/app/bin/kydrive-sync|/app/bin/$core|" "$manifest" >"$krotri"
  if ! grep -q -- '-DKY_BRAND=krotri' "$krotri" || ! grep -q 'build -tags=krotri,httpsonly ' "$krotri" || ! grep -qx "command: $app" "$krotri" \
    || ! grep -q -- "-o /app/bin/$core " "$krotri" || grep -q '~/KyDrive\|kysecurity' "$krotri"; then
    echo "the manifest changed: it does not become Krotri Drive's" >&2; exit 1
  fi
  manifest=$krotri
fi
work=${BUILD_DIR:-build-flatpak}
read -ra builder <<<"${FLATPAK_BUILDER:-flatpak-builder}"
"${builder[@]}" --user --force-clean --disable-rofiles-fuse --state-dir="$work/state" --repo="$work/repo" "$work/app" "$manifest"
flatpak build-bundle --runtime-repo=https://dl.flathub.org/repo/flathub.flatpakrepo "$work/repo" "$out" "$id"
