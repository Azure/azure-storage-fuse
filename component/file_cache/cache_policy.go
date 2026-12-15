// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"fmt"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"
)

const DefaultEvictTime = 10

type cachePolicyConfig struct {
	local        *localStore
	cacheTimeout uint32
	maxEviction  uint32

	maxSizeMB     float64
	highThreshold float64
	lowThreshold  float64

	files *fileTable

	policyTrace bool
	statsFn     func(op, key string, val any)
}

// cachePolicy tracks cached files by object name: the path relative to the cache directory,
// which is also the key of its entry in the fileTable.
type cachePolicy interface {
	StartPolicy() error
	ShutdownPolicy() error

	CacheValid(name string)      // Mark the file as hit
	CacheTouch(name string)      // Mark the file as hit if it's cached, without caching it otherwise
	CacheInvalidate(name string) // Invalidate the file
	CachePurge(name string)      // Schedule the file for deletion
	CachePurgeNow(name string)   // Try deletion immediately without waiting for a busy file

	IsCached(name string) bool // Whether or not the cache policy considers this file cached

	Name() string // The name of the policy
}

// getUsagePercentage returns the current cache usage as a percentage of maxSizeMB.
func getUsagePercentage(path string, maxSizeMB float64, statsFn func(op, key string, val any)) float64 {
	if maxSizeMB <= 0 {
		// This should not happen as we validate config during startup. But log and return 0 to avoid division by zero
		// Even if the user doesn't set max size, it will be set to the default value
		log.Crit("cachePolicy::getUsagePercentage : invalid max size configured %f MB", maxSizeMB)
		return 0
	}

	// We need to compute % usage of temp directory against configured limit
	curSize, err := common.GetUsage(path)
	if err != nil {
		log.Err("cachePolicy::getUsagePercentage : failed to get directory usage for %s [%v]", path, err)
	}

	usagePercent := (curSize / maxSizeMB) * 100

	log.Debug("cachePolicy::getUsagePercentage : current cache usage : %f%%", usagePercent)

	if statsFn != nil {
		statsFn(stats_manager.Replace, cacheUsage, fmt.Sprintf("%f MB", curSize))
		statsFn(stats_manager.Replace, usgPer, fmt.Sprintf("%f%%", usagePercent))
	}

	return usagePercent
}
