# BlobFuse2 container images

The BlobFuse2 container image runs Ubuntu 22.04 with BlobFuse2 and `fuse3`. When the container starts, it mounts an Azure Storage container at `/mnt/blobfuse_mnt`, with the settings in [config.yaml](config.yaml) and the storage account that you pass in environment variables.

Releases after 2.5.6 are published for x86_64 and arm64 to the GitHub Container Registry (GHCR) and to Azure Container Registry (ACR). Both registries serve the same images, built from the signed release packages. Images of older releases differ by registry, as described below. You don't need to sign in to pull images.

## Pull an image

### From the GitHub Container Registry

GHCR is the simplest choice: one image name works on x86_64 and arm64 hosts, and Docker pulls the image for your host.

```bash
docker pull ghcr.io/azure/blobfuse2:latest
```

| Tag | Image |
| --- | --- |
| `latest` | The newest release. |
| `<major>.<minor>`, such as `2.5` | The newest release of that line. |
| `<version>` | That release. |
| `<version>-preview.<number>` | A preview release. Previews don't move the `latest` and `<major>.<minor>` tags. |

Images of 2.5.6 and earlier releases were built from source and are for x86_64 only. They're tagged `blobfuse2-<version>`, such as `blobfuse2-2.5.6`, instead of `<version>`, and have no `<major>.<minor>` tags. The [package page](https://github.com/Azure/azure-storage-fuse/pkgs/container/blobfuse2) lists all tags.

### From Azure Container Registry

ACR has a repository for each architecture and release, with `latest` as its only tag. Pull the repository for the architecture of your host:

```bash
# x86_64
docker pull blobfuse2containers.azurecr.io/azure-blobfuse2-x86_64.<version>
# arm64
docker pull blobfuse2containers.azurecr.io/azure-blobfuse2-arm64.<version>
```

Preview releases have repositories too, named `azure-blobfuse2-<architecture>.<version>-preview.<number>`.

ACR has x86_64 images from release 2.1.1 and arm64 images from release 2.2.0, except for releases 2.3.x and 2.5.4 to 2.5.6. The `azure-blobfuse2-mariner-x86_64.<version>` (CBL-Mariner 2.0, up to 2.5.3) and `azure-blobfuse2.<version>` (2.0.0 to 2.1.0) repositories are no longer updated.

## Run a container

Pass the storage account and the container to mount in environment variables. This example uses an account key; [Credentials](#credentials) lists the other options.

```bash
export AZURE_STORAGE_ACCOUNT=<storage account name>
export AZURE_STORAGE_ACCOUNT_CONTAINER=<container name>
export AZURE_STORAGE_ACCESS_KEY=<account key>

docker run -d --name blobfuse2 \
    --cap-add SYS_ADMIN --device /dev/fuse --security-opt apparmor=unconfined \
    -e AZURE_STORAGE_ACCOUNT -e AZURE_STORAGE_ACCOUNT_CONTAINER -e AZURE_STORAGE_ACCESS_KEY \
    ghcr.io/azure/blobfuse2:latest
```

- `--cap-add SYS_ADMIN` and `--device /dev/fuse` let BlobFuse2 mount inside the container.
- `--security-opt apparmor=unconfined` is needed on hosts that use AppArmor, such as Ubuntu, because Docker's default AppArmor profile doesn't allow mounts.
- `-e <name>` without a value passes the variable from your shell, so the key doesn't appear in the command line.

The container runs for as long as the storage container is mounted. To use the mount, open a shell in the container:

```bash
docker exec -it blobfuse2 bash
ls /mnt/blobfuse_mnt
```

BlobFuse2 logs to `/var/log/blobfuse2.log` in the container. If the container stops right after it starts, `docker logs blobfuse2` shows why the mount failed.

To unmount the storage container, run `docker exec blobfuse2 bash unfuse`. The container stops when the storage container is unmounted; remove it with `docker rm blobfuse2`. Avoid `docker stop`: the container doesn't handle the stop signal, so after 10 seconds Docker kills BlobFuse2 instead of unmounting it, and writes that are still in progress can be lost.

### Credentials

| Variable | Description |
| --- | --- |
| `AZURE_STORAGE_ACCOUNT` | Name of the storage account. Required. |
| `AZURE_STORAGE_ACCOUNT_CONTAINER` | Name of the container to mount. Required. |
| `AZURE_STORAGE_ACCESS_KEY` | Account key. |
| `AZURE_STORAGE_SAS_TOKEN` | SAS token, instead of an account key. |
| `AZURE_STORAGE_IDENTITY_CLIENT_ID` | Client ID of a user-assigned managed identity. |
| `AZURE_STORAGE_SPN_TENANT_ID`, `AZURE_STORAGE_SPN_CLIENT_ID` and `AZURE_STORAGE_SPN_CLIENT_SECRET` | Tenant ID, client ID and client secret of a service principal. |

If you set none of the key, SAS, managed identity and service principal variables, BlobFuse2 uses the managed identity of the VM. Pass each variable that you set with `-e`.

### Use your own configuration

By default, the container mounts with [config.yaml](config.yaml), which caches files in `/tmp/blobfuse_temp` and logs to syslog. To use other settings, mount your own configuration file over it:

```bash
docker run -d --name blobfuse2 \
    --cap-add SYS_ADMIN --device /dev/fuse --security-opt apparmor=unconfined \
    -v "$PWD/config.yaml:/usr/share/blobfuse2/config.yaml:ro" \
    ghcr.io/azure/blobfuse2:latest
```

[baseConfig.yaml](../setup/baseConfig.yaml) describes every setting. The storage account can be in the file or in environment variables, and paths in the file refer to the container. To keep the file cache on a host disk, mount a host directory at `/tmp/blobfuse_temp`, for example with `-v /mnt/blobfuse2cache:/tmp/blobfuse_temp`.
Use a dedicated cache directory owned by the UID running BlobFuse2 in the container, with no group or other permissions (for example, `0700`). If the old cache was shared, use a fresh directory.

## Build an image

[buildcontainer.sh](buildcontainer.sh) builds an image from the source in this repository. It builds BlobFuse2 with [build.sh](../build.sh), so it needs the Go version in [go.mod](../go.mod) and `libfuse3-dev`, and it runs Docker with `sudo`. Run it from this directory:

```bash
cd docker
./buildcontainer.sh Dockerfile x86_64
```

The image is built for the architecture of your machine; the second argument only goes into its name. The image is named `azure-blobfuse2-<architecture>.<version>`, with the version that the built BlobFuse2 reports, and runs like a published image.

## How release images are published

1. When maintainers run the release pipeline, [blobfuse2-release.yaml](../blobfuse2-release.yaml), with **Publish Container Images to ACR** selected, the `PublishContainers` stage runs after the tests of the release pass. It uses [release-image.sh](release-image.sh) to build the x86_64 and arm64 images from the signed Ubuntu 22.04 packages of the run, checks that they report the release version, and pushes them to ACR with the `AZTEST_DOCKER_REG_USER` and `AZTEST_DOCKER_REG_PWD` secrets of the `NightlyBlobFuse` variable group.
2. When the release tag is created, the [Publish Container Image](../.github/workflows/publish-container.yml) workflow runs [publish-ghcr.sh](publish-ghcr.sh). It waits for the ACR images, copies them into one multi-architecture image in GHCR, and sets the tags described above.

If the workflow fails, for example because it stopped waiting before the ACR images were pushed, run it again from the **Actions** tab with the release tag.
