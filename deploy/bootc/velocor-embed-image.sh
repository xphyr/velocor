#!/bin/bash
# Build-time helper of deploy/bootc/Containerfile (docs/review-history.md L-5): embed a container
# image in the OS image as an OCI layout directory, /usr/share/velocor/images/<name>.
#
#   velocor-embed-image <repo[:tag]@sha256:...> <name> [first-layer]
#
# A layout keeps each blob as a file named by its digest, so an image that didn't change is the
# same bytes in the next build. Each embedded image is a layer of its own (one RUN per image), and
# with "first-layer" only the image's first layer blob is copied: velod's Fedora base, a layer of
# its own that stays the same while only velod changes. Modification times are set to the epoch
# (ostree, which deploys the image, records none anyway), so a layer is the same from build to
# build when its contents are, and an upgrade downloads only what changed.
#
# Reads IMAGE_TAG (the name given to an image referenced by digest only), INSECURE_REGISTRY and
# the registry credentials at /run/secrets/registry-auth (a build secret, if not empty).
set -euo pipefail

ref=${1:?usage: $0 <repo[:tag]@sha256:...> <name> [first-layer]}
name=${2:?usage: $0 <repo[:tag]@sha256:...> <name> [first-layer]}
part=${3:-all}
case "$ref" in
  */*@sha256:*) ;;
  *) echo "$name image '$ref' must be pinned by digest (repo@sha256:...)" >&2; exit 1 ;;
esac
repo="${ref%@*}" tag="${IMAGE_TAG:-pinned}"
case "${repo##*/}" in *:*) tag="${repo##*:}"; repo="${repo%:*}" ;; esac
src="docker://${repo}@${ref##*@}"

opts=(-q)
[[ "${INSECURE_REGISTRY:-false}" == "true" ]] && opts+=(--src-tls-verify=false)
[[ -s /run/secrets/registry-auth ]] && opts+=(--authfile /run/secrets/registry-auth)

dir="/usr/share/velocor/images/$name"
mkdir -p "$dir/blobs/sha256"
case "$part" in
  first-layer)
    tmp="$(mktemp -d /var/tmp/embed.XXXXXX)"
    skopeo copy "${opts[@]}" "$src" "oci:$tmp:$repo:$tag"
    first="$(skopeo inspect --raw "oci:$tmp" | jq -er '.layers[0].digest')"
    cp "$tmp/blobs/sha256/${first#sha256:}" "$dir/blobs/sha256/"
    rm -rf "$tmp"
    ;;
  all)
    # Blobs already in the layout (the first layer) are kept as they are, not written again.
    skopeo copy "${opts[@]}" "$src" "oci:$dir:$repo:$tag"
    echo "$name: $(jq -r '.manifests[0].digest' "$dir/index.json") ($repo:$tag)"
    ;;
  *) echo "unknown part '$part'" >&2; exit 1 ;;
esac

# Only what this step wrote: the files of an earlier step (already at the epoch) are left alone,
# as changing so much as their time would copy them into this step's layer.
find "$dir" -newermt @1 -exec touch -h -d @0 {} +
touch -h -d @0 /usr/share/velocor/images /usr/share/velocor /usr/share /usr
