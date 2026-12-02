#!/usr/bin/env bash
# The RPM manifests the images carry (/usr/share/velocor/rpms.txt, written at build time by
# deploy/containers/rpm-manifest.sh; TODO B14):
#
#   hack/rpms.sh get <image> <file>    copy an image's manifest out (without running the image)
#   hack/rpms.sh get-list <list> <dir> <name>
#                                      the same for each image of a local manifest list, to
#                                      <dir>/<name>-<arch>.txt
#   hack/rpms.sh diff <old> <new>      what changed between two builds; each is a manifest file or
#                                      an image reference (pulled if needed)
#
# PODMAN (default podman).
set -euo pipefail
PODMAN="${PODMAN:-podman}"
MANIFEST=/usr/share/velocor/rpms.txt

get() {
	local image="$1" out="$2" ctr rc=0
	ctr="$("$PODMAN" create -q --entrypoint /bin/true "$image")"
	mkdir -p "$(dirname "$out")"
	if ! "$PODMAN" cp "$ctr:$MANIFEST" "$out"; then
		echo "rpms: $image has no $MANIFEST (built before B14?)" >&2
		rc=1
	fi
	"$PODMAN" rm -f "$ctr" >/dev/null
	return "$rc"
}

# A local list's images are found by their manifest digests: podman resolves the list's own name
# (with or without --platform) to the build host's image only.
get_list() {
	local list="$1" dir="$2" name="$3" arch digest id
	while read -r arch digest; do
		id="$("$PODMAN" images -a --no-trunc --digests --format '{{.Digest}} {{.ID}}' | awk -v d="$digest" '$1 == d && !n++ { print $2 }')"
		[[ -n "$id" ]] || { echo "rpms: no local image for $list $arch ($digest)" >&2; return 1; }
		get "$id" "$dir/$name-$arch.txt"
	done < <("$PODMAN" manifest inspect "$list" | jq -r '.manifests[] | "\(.platform.architecture) \(.digest)"')
}

# A manifest as "name.arch<TAB>epoch:version-release", packages only.
table() {
	awk -F'\t' '!/^#/ && NF >= 3 { print $1 "." $3 "\t" $2 }' "$1" | sort
}

diff_manifests() {
	local side
	tmp="$(mktemp -d)"
	trap 'rm -r -- "$tmp"' EXIT
	for side in old new; do
		if [[ -f "$1" ]]; then cp "$1" "$tmp/$side"; else get "$1" "$tmp/$side"; fi
		table "$tmp/$side" > "$tmp/$side.t"
		shift
	done
	join -t $'\t' -a 1 -a 2 -e - -o 0,1.2,2.2 "$tmp/old.t" "$tmp/new.t" |
		awk -F'\t' '
			$2 == "-" { added = added sprintf("  + %s %s\n", $1, $3); na++; next }
			$3 == "-" { removed = removed sprintf("  - %s %s\n", $1, $2); nr++; next }
			$2 != $3  { changed = changed sprintf("  ~ %s %s -> %s\n", $1, $2, $3); nc++ }
			END {
				printf "%d changed, %d added, %d removed\n", nc, na, nr
				printf "%s%s%s", changed, added, removed
			}'
	if ! diff <(grep '^# key' "$tmp/old") <(grep '^# key' "$tmp/new") >/dev/null; then
		echo "trusted signing keys changed:"
		diff <(grep '^# key' "$tmp/old") <(grep '^# key' "$tmp/new") | sed -n 's/^\([<>]\) # key /  \1 /p'
	fi
}

case "${1:-}" in
	get) [[ $# -eq 3 ]] || { echo "usage: $0 get <image> <file>" >&2; exit 2; }; get "$2" "$3" ;;
	get-list) [[ $# -eq 4 ]] || { echo "usage: $0 get-list <list> <dir> <name>" >&2; exit 2; }; get_list "$2" "$3" "$4" ;;
	diff) [[ $# -eq 3 ]] || { echo "usage: $0 diff <old> <new>" >&2; exit 2; }; diff_manifests "$2" "$3" ;;
	*) echo "usage: $0 get <image> <file> | get-list <list> <dir> <name> | diff <old> <new>" >&2; exit 2 ;;
esac
