// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package file_cache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal/stats_manager"
)

const DefaultEvictTime = 10

type cachePolicyConfig struct {
	tmpPath      string
	cacheTimeout uint32
	maxEviction  uint32

	maxSizeMB     float64
	highThreshold float64
	lowThreshold  float64

	fileLocks *common.LockMap

	policyTrace bool
	statsFn     func(op, key string, val any)
}

// cachePolicy tracks cached files by object name: the path relative to the cache directory,
// which is also the key of the file's lock in fileLocks.
type cachePolicy interface {
	StartPolicy() error
	ShutdownPolicy() error

	UpdateConfig(cachePolicyConfig) error

	CacheValid(name string)      // Mark the file as hit
	CacheInvalidate(name string) // Invalidate the file
	CachePurge(name string)      // Schedule the file for deletion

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

// deleteFile deletes a local cache file, adjusting permissions if needed.
func deleteFile(name string) error {
	log.Debug("cachePolicy::deleteFile : attempting to delete %s", name)

	err := os.Remove(name)
	if err != nil && errors.Is(err, fs.ErrPermission) {
		// File is not having delete permissions so change the mode and retry deletion
		log.Warn("cachePolicy::deleteFile : failed to delete %s due to permission", name)

		err = os.Chmod(name, os.FileMode(0666))
		if err != nil {
			log.Err("cachePolicy::deleteFile : %s failed to reset permissions", name)
			return err
		}

		err = os.Remove(name)
	} else if err != nil && errors.Is(err, fs.ErrNotExist) {
		log.Debug("cachePolicy::deleteFile : %s does not exist in local cache", name)
		return nil
	}

	if err != nil {
		log.Err("cachePolicy::DeleteItem : Failed to delete local file %s [%v]", name, err.Error())
		return err
	}

	return nil
}
