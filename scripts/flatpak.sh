#!/usr/bin/env bash
# Builds the Linux Flatpak bundle for this machine's architecture:
#   KY_BRAND=krotri|ky scripts/flatpak.sh OUTPUT.flatpak   (default krotri)
# Needs flatpak-builder and, from Flathub, org.kde.Platform and org.kde.Sdk 6.11 and
# org.freedesktop.Sdk.Extension.golang. FLATPAK_BUILDER names another builder command,
# BUILD_DIR where the build tree, state and repo go.
set -euo pipefail
brand=${KY_BRAND:-krotri}
out=$(realpath -m "${1:?usage: KY_BRAND=krotri|ky scripts/flatpak.sh OUTPUT.flatpak}")
cd "$(dirname "$0")/.."
dir=linux/packaging/flatpak
manifest=$dir/com.kysecurity.drive.yml
case $brand in
krotri) ;;
ky)
  # The same manifest with the Ky switches; it sits beside the original for its relative paths.
  ky=$dir/.com.kysecurity.drive.ky.yml
  trap 'rm -f "$ky"' EXIT
  sed -e 's/-DKY_BRAND=krotri/-DKY_BRAND=ky/' -e 's/go build -tags=httpsonly /go build -tags=ky,httpsonly /' "$manifest" >"$ky"
  if ! grep -q -- '-DKY_BRAND=ky' "$ky" || ! grep -q 'build -tags=ky,httpsonly ' "$ky"; then echo "the manifest changed: no Ky switches" >&2; exit 1; fi
  manifest=$ky
  ;;
*) echo "KY_BRAND must be krotri or ky, not '$brand'" >&2; exit 2 ;;
esac
work=${BUILD_DIR:-build-flatpak}
read -ra builder <<<"${FLATPAK_BUILDER:-flatpak-builder}"
"${builder[@]}" --user --force-clean --disable-rofiles-fuse --state-dir="$work/state" --repo="$work/repo" "$work/app" "$manifest"
flatpak build-bundle --runtime-repo=https://dl.flathub.org/repo/flathub.flatpakrepo "$work/repo" "$out" com.kysecurity.drive
