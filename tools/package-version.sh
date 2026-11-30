#!/bin/bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
    echo "Usage: $0 <application-version> [release-tag]" >&2
    exit 2
fi

version=$1
if ! [[ $version =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-preview\.(0|[1-9][0-9]*))?$ ]]; then
    echo "ERROR: Invalid application version '$version'; expected X.Y.Z or X.Y.Z-preview.N without leading zeroes" >&2
    exit 1
fi

if [ "$#" -eq 2 ] && [ "$2" != "blobfuse2-$version" ]; then
    echo "ERROR: Release tag '$2' does not match application version '$version'; expected blobfuse2-$version" >&2
    exit 1
fi

printf '%s\n' "${version/-preview./\~preview.}"
