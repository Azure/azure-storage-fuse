#!/bin/bash
# Publishes the container image of a blobfuse2 release to ghcr.io/azure/blobfuse2. The release pipeline
# builds the x86_64 and arm64 images from the signed packages of the release and pushes them to
# blobfuse2containers.azurecr.io. This script copies them into one multi-platform image, so that both
# registries serve the same images.
#
#   publish-ghcr.sh [--dry-run] <release tag>
#
# <release tag> is the Git tag of the release, such as blobfuse2-2.5.7 or blobfuse2-2.5.7-preview.1. The
# image is tagged with the version, such as 2.5.7 or 2.5.7-preview.1. A release that isn't a preview is
# also tagged <major>.<minor> if it's the newest release of that line, and latest if it's the newest
# release. --dry-run shows the tags and the image index without pushing them.
#
# SOURCE_REGISTRY, IMAGE, REPO_URL and WAIT_MINUTES override the defaults below, for example to test the
# script against a local registry.
set -euo pipefail

source_registry=${SOURCE_REGISTRY:-blobfuse2containers.azurecr.io}
image=${IMAGE:-ghcr.io/azure/blobfuse2}
repo_url=${REPO_URL:-${GITHUB_SERVER_URL:-https://github.com}/${GITHUB_REPOSITORY:-Azure/azure-storage-fuse}}
# The release pipeline pushes the images after it creates the release and its tag, so wait for them.
wait_minutes=${WAIT_MINUTES:-120}

fail() {
    if [ "${GITHUB_ACTIONS:-}" = true ]; then
        # Shows the reason on the run summary and in failure notifications of GitHub Actions.
        echo "::error::$*"
    else
        echo "ERROR: $*" >&2
    fi
    exit 1
}

dry_run=false
if [ "${1:-}" = --dry-run ]; then
    dry_run=true
    shift
fi
if [ $# -ne 1 ]; then
    echo "Usage: $0 [--dry-run] <release tag>" >&2
    exit 2
fi
tag=$1

[[ $tag =~ ^blobfuse2-(([0-9]+)\.([0-9]+)\.[0-9]+)(-preview\.[0-9]+)?$ ]] ||
    fail "$tag isn't a release tag such as blobfuse2-2.5.7 or blobfuse2-2.5.7-preview.1"
major=${BASH_REMATCH[2]}
minor=${BASH_REMATCH[3]}
preview=${BASH_REMATCH[4]}
version=${tag#blobfuse2-}

git ls-remote --exit-code --tags --refs "$repo_url" "refs/tags/$tag" >/dev/null ||
    fail "Couldn't find the tag $tag in $repo_url"

deadline=$((SECONDS + wait_minutes * 60))
error_file=$(mktemp)
trap 'rm -f "$error_file"' EXIT
sources=()
for arch in x86_64 arm64; do
    source="$source_registry/azure-blobfuse2-$arch.$version"
    until manifest=$(docker buildx imagetools inspect --format '{{json .Manifest}}' "$source:latest" 2>"$error_file"); do
        if [ "$SECONDS" -ge "$deadline" ]; then
            fail "$source:latest isn't available after $wait_minutes minutes: $(tr '\n' ' ' < "$error_file")Run the release pipeline for $tag with 'Publish Container Images to ACR' selected, then publish $tag again."
        fi
        echo "Waiting for the release pipeline to push $source:latest"
        sleep 60
    done
    digest=$(jq -r .digest <<< "$manifest")
    [[ $digest == sha256:* ]] || fail "Couldn't get the digest of $source:latest"
    # Use the digest, so that the image that's checked below is the image that's published.
    sources+=("$source@$digest")
done

# Choose the tags after waiting, so that a newer release that was published in the meantime keeps them.
tags=("$version")
if [ -z "$preview" ]; then
    # Versions of the releases that aren't previews, oldest first.
    releases=$(git ls-remote --tags --refs "$repo_url" 'blobfuse2-*' |
        sed -n 's|^.*refs/tags/blobfuse2-\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)$|\1|p' | sort -V)
    # Only the newest release of a line moves <major>.<minor>, and only the newest release moves latest,
    # so that publishing an older release again doesn't move them back.
    newest_in_line=$(awk -F. -v major="$major" -v minor="$minor" '$1 == major && $2 == minor' <<< "$releases" | tail -n 1)
    if [ "$version" = "$newest_in_line" ]; then
        tags+=("$major.$minor")
    fi
    if [ "$version" = "$(tail -n 1 <<< "$releases")" ]; then
        tags+=(latest)
    fi
fi

index=$(docker buildx imagetools create --dry-run "${sources[@]}")
platforms=$(jq -r '[.manifests[]
    | select(.annotations["vnd.docker.reference.type"] != "attestation-manifest")
    | "\(.platform.os)/\(.platform.architecture)"] | sort | join(" ")' <<< "$index")
if [ "$platforms" != "linux/amd64 linux/arm64" ]; then
    fail "The images of $version are for $platforms instead of linux/amd64 and linux/arm64"
fi

echo "Publishing ${sources[*]} as $image with the tags: ${tags[*]}"
if $dry_run; then
    echo "$index"
    exit 0
fi

tag_args=()
for t in "${tags[@]}"; do
    tag_args+=(--tag "$image:$t")
done
docker buildx imagetools create "${tag_args[@]}" "${sources[@]}"

expected=$(jq -cS . <<< "$index")
for t in "${tags[@]}"; do
    if [ "$(docker buildx imagetools inspect --raw "$image:$t" | jq -cS .)" != "$expected" ]; then
        fail "$image:$t doesn't serve the image index that was published"
    fi
done
echo "Published $image with the tags: ${tags[*]}"
