// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package libfuse

import (
	"strconv"

	"github.com/Azure/azure-storage-fuse/v2/internal/telemetry"
)

func (lf *Libfuse) telemetryReady(major int, runtimeVersion string) {
	props := map[string]string{
		"fuse_api_major":              strconv.Itoa(major),
		"libfuse_runtime_version":     runtimeVersion,
		"fuse_max_threads_configured": strconv.FormatUint(uint64(lf.maxFuseThreads), 10),
	}
	telemetry.Ready(props)
}
