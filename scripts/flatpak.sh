#!/usr/bin/env bash
# Builds the Linux Flatpak bundle for this machine's architecture:
#   KY_BRAND=ky|krotri scripts/flatpak.sh OUTPUT.flatpak   (default ky)
# Needs flatpak-builder and, from Flathub, org.kde.Platform and org.kde.Sdk 6.11 and
# org.freedesktop.Sdk.Extension.golang. FLATPAK_BUILDER names another builder command,
# BUILD_DIR where the build tree, state and repo go.
# OUTPUT gets its name only once scripts/check-channel.py has passed the finished bundle. An older one
# is removed first, so after a failure or Ctrl-C there is none. A second build with the same BUILD_DIR
# or into the same folder is refused at once and touches nothing (scripts/test_flatpak.py).
set -euo pipefail
usage='usage: KY_BRAND=ky|krotri scripts/flatpak.sh OUTPUT.flatpak'
brand=${KY_BRAND:-ky}
name=$(basename -- "${1:?$usage}")
# Only the way to the folder may go through links: one at the name itself leads to somebody's file.
folder=$(realpath -m -- "$(dirname -- "$1")")
out=$folder/$name
if [[ -L $out || ( -e $out && ! -f $out ) ]]; then echo "$out is not an ordinary file. Nothing was built or changed." >&2; exit 1; fi
cd "$(dirname "$0")/.."
dir=linux/packaging/flatpak
manifest=$dir/com.kysecurity.drive.yml
names=$(python3 -Ic 'import json, sys; a = json.load(open(sys.argv[1]))[sys.argv[2]]; print(a["id"], a["app"], a["core"])' linux/packaging/apps.json "$brand") \
  || { echo "KY_BRAND must be ky or krotri, not '$brand'" >&2; exit 2; }
read -r id app core <<<"$names"
work=$(realpath -m -- "${BUILD_DIR:-build-flatpak}")
mkdir -p "$folder" "$work"
# The kernel lets go of a lock when the last program of the build has ended, however it ended.
only_one() {
  local code=0
  flock -n -E 75 "$1" || code=$?
  if [ "$code" = 75 ]; then echo "Another build is using $2. Nothing was built or changed." >&2; exit 1; fi
  if [ "$code" != 0 ]; then echo "$2 cannot be locked, so two builds could mix. Nothing was built or changed." >&2; exit 1; fi
}
exec 8<"$work"
only_one 8 "$work"
if ! [ "$folder" -ef "$work" ]; then
  exec 9<"$folder"
  only_one 9 "$folder"
fi
krotri='' unchecked=''
trap 'rm -f "$krotri"; rm -rf "$unchecked"' EXIT
# Also when the program that was running takes the signal for itself and ends well.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
rm -f "$out"
# Of this run alone. A build that was killed leaves its own; that is nobody else's to clear.
unchecked=$(mktemp -d "$folder/.$name.unchecked-XXXXXX")
if [ "$brand" = krotri ]; then
  # The same manifest with Krotri Drive's ID, folders, program names and switches, beside the original for its relative paths.
  krotri=$(mktemp "$dir/.krotri-XXXXXX.yml")
  sed -e "s/com\.kysecurity\.drive/$id/" -e 's|~/KyDrive|~/Krotri Drive|' -e 's/-DKY_BRAND=ky/-DKY_BRAND=krotri/' \
    -e 's/go build -tags=httpsonly /go build -tags=krotri,httpsonly /' \
    -e "s/^command: .*/command: $app/" -e "s|/app/bin/kydrive-sync|/app/bin/$core|" "$manifest" >"$krotri"
  if ! grep -q -- '-DKY_BRAND=krotri' "$krotri" || ! grep -q 'build -tags=krotri,httpsonly ' "$krotri" || ! grep -qx "command: $app" "$krotri" \
    || ! grep -q -- "-o /app/bin/$core " "$krotri" || grep -q '~/KyDrive\|kysecurity' "$krotri"; then
    echo "the manifest changed: it does not become Krotri Drive's" >&2; exit 1
  fi
  manifest=$krotri
fi
read -ra builder <<<"${FLATPAK_BUILDER:-flatpak-builder}"
"${builder[@]}" --user --force-clean --disable-rofiles-fuse --state-dir="$work/state" --repo="$work/repo" "$work/app" "$manifest"
flatpak build-bundle --runtime-repo=https://dl.flathub.org/repo/flathub.flatpakrepo "$work/repo" "$unchecked/$name" "$id"
check=(python3)
if ! command -v ostree >/dev/null; then
  # flatpak-builder's own Flatpak has the tools the check needs.
  check=(flatpak run --filesystem="$PWD:ro" --filesystem="$folder:ro" --command=python3 org.flatpak.Builder)
fi
"${check[@]}" "$PWD/scripts/check-channel.py" "$brand" "$unchecked/$name"
mv -fT "$unchecked/$name" "$out"
