#!/bin/bash
# Builds and publishes the container image of a blobfuse2 release from its signed
# Ubuntu 22.04 package, so that the image runs the binary that was signed and tested.
#
#   release-image.sh build x86_64|arm64 <package.deb>
#       Build the image and check that it runs the blobfuse2 version of the package.
#   release-image.sh push x86_64|arm64 <package.deb>
#       Push the image built from the package, then pull it back to check that the
#       registry serves the same image. The registry credentials are read from
#       REGISTRY_USERNAME and REGISTRY_PASSWORD.
#
# Images are named <registry>/azure-blobfuse2-<arch>.<version>:latest, like the images
# of earlier releases.
set -euo pipefail

registry=blobfuse2containers.azurecr.io
docker_dir=$(cd "$(dirname "$0")" && pwd)

fail() {
    if [ "${TF_BUILD:-}" = True ]; then
        # Shows the reason on the run summary and in failure notifications of Azure Pipelines.
        echo "##vso[task.logissue type=error]$*"
    else
        echo "ERROR: $*" >&2
    fi
    exit 1
}

if [ $# -ne 3 ] || { [ "$1" != build ] && [ "$1" != push ]; }; then
    echo "Usage: $0 build|push x86_64|arm64 <package.deb>" >&2
    exit 2
fi
action=$1
arch=$2
package=$3

case $arch in
    x86_64) platform=linux/amd64 ;;
    arm64) platform=linux/arm64 ;;
    *) fail "Unsupported architecture $arch, expected x86_64 or arm64" ;;
esac

[ -f "$package" ] || fail "Package $package doesn't exist"
package_arch=$(dpkg-deb --field "$package" Architecture)
[ "$package_arch" = "${platform#linux/}" ] || fail "$package is an $package_arch package, not ${platform#linux/}"

version=$(dpkg-deb --field "$package" Version)
application_version=${version/\~preview./-preview.}
image="$registry/azure-blobfuse2-$arch.$application_version:latest"

build_image() {
    work=$(mktemp -d)
    trap 'rm -rf "$work"' EXIT

    # The Dockerfile copies the binary and its syslog and logrotate configuration from the build context.
    dpkg-deb --extract "$package" "$work/package"
    mkdir "$work/context"
    cp "$work/package/usr/bin/blobfuse2" "$work/context/blobfuse2"
    cp "$work/package/etc/rsyslog.d/11-blobfuse2.conf" "$work/context/11-blobfuse2.conf"
    cp "$work/package/etc/logrotate.d/blobfuse2" "$work/context/blobfuse2-logrotate"
    cp "$docker_dir/Dockerfile" "$docker_dir/config.yaml" "$work/context/"

    docker build --pull --platform "$platform" --tag "$image" "$work/context"

    local output reported
    output=$(docker run --rm --platform "$platform" --entrypoint blobfuse2 "$image" --version)
    # Without the image's entry point, syslog isn't running, so blobfuse2 also prints its log to stdout.
    reported=$(sed -n '/^blobfuse2 version /p' <<< "$output" | tail -n 1)
    # Older preview binaries report the Linux package version rather than SemVer.
    [ "${reported/\~preview./-preview.}" = "blobfuse2 version $application_version" ] ||
        fail "$image reports '$output' instead of 'blobfuse2 version $application_version'"
    echo "Built $image"
}

push_image() {
    # Azure Pipelines passes "$(NAME)" through unchanged when the variable NAME isn't defined.
    # shellcheck disable=SC2016
    if [ -z "${REGISTRY_USERNAME:-}" ] || [ -z "${REGISTRY_PASSWORD:-}" ] ||
        [[ $REGISTRY_USERNAME == '$('* ]] || [[ $REGISTRY_PASSWORD == '$('* ]]; then
        fail "REGISTRY_USERNAME and REGISTRY_PASSWORD must be set to the credentials of $registry"
    fi

    local built pulled
    built=$(docker image inspect --format '{{.Id}}' "$image") || fail "$image doesn't exist, build it first"

    printf '%s' "$REGISTRY_PASSWORD" | docker login "$registry" --username "$REGISTRY_USERNAME" --password-stdin
    trap 'docker logout "$registry" >/dev/null 2>&1 || true' EXIT
    docker push "$image"

    # Pull the image back to check that the registry serves the image that was built and tested.
    docker image rm "$image" >/dev/null
    docker pull --platform "$platform" "$image" >/dev/null
    pulled=$(docker image inspect --format '{{.Id}}' "$image")
    [ "$pulled" = "$built" ] || fail "$registry serves $pulled as $image instead of $built"
    echo "Pushed $image ($built)"
}

case $action in
    build) build_image ;;
    push) push_image ;;
esac
