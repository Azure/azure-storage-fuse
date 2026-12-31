// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal/monitoripc"
	hmcommon "github.com/Azure/azure-storage-fuse/v2/tools/health-monitor/common"
	hminternal "github.com/Azure/azure-storage-fuse/v2/tools/health-monitor/internal"
	_ "github.com/Azure/azure-storage-fuse/v2/tools/health-monitor/monitor"
)

var ipcVersion string

func getMonitors() []hminternal.Monitor {
	compMap := map[string]bool{
		hmcommon.BlobfuseStats:     hmcommon.NoBfsMon,
		hmcommon.CpuMemoryProfiler: (hmcommon.NoCpuProf && hmcommon.NoMemProf),
		hmcommon.NetworkProfiler:   hmcommon.NoNetProf,
		hmcommon.FileCacheMon:      hmcommon.NoFileCacheMon,
	}

	comps := make([]hminternal.Monitor, 0)

	for name, disabled := range compMap {
		if !disabled {
			obj, err := hminternal.GetMonitor(name)
			if err != nil {
				log.Err("main::getMonitors : [%v]", err)
				continue
			}
			comps = append(comps, obj)
		}
	}

	return comps
}

func main() {
	flag.Parse()

	if ipcVersion != monitoripc.Version {
		fmt.Fprintf(os.Stderr, "health-monitor: unsupported IPC version %q\n", ipcVersion)
		os.Exit(1)
	}

	if hmcommon.CheckVersion {
		fmt.Printf("health-monitor version %s\n", hmcommon.BfuseMonitorVersion)
		return
	}

	err := log.SetDefaultLogger("syslog", common.LogConfig{
		Level:       common.ELogLevel.LOG_DEBUG(),
		FilePath:    common.ExpandPath(hmcommon.DefaultLogFile),
		MaxFileSize: common.DefaultMaxLogFileSize,
		FileCount:   common.DefaultLogFileCount,
		TimeTracker: false,
		Tag:         hmcommon.BfuseMon,
	})

	if err != nil {
		fmt.Printf("Health Monitor: error initializing logger [%v]", err)
		os.Exit(1)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(hmcommon.Pid))
	if err != nil || pid <= 0 {
		fmt.Fprintln(os.Stderr, "health-monitor: expected a positive numeric blobfuse2 PID")
		log.Err("main::main : expected a positive numeric blobfuse2 PID")
		os.Exit(1)
	}
	hmcommon.Pid = strconv.Itoa(pid)

	if hmcommon.OutputPath == "" {
		currDir, err := os.Getwd()
		if err != nil {
			fmt.Printf("health-monitor : failed to get current directory [%v]\n", err)
			log.Err("main::main : failed to get current directory [%v]", err)
			os.Exit(1)
		}
		hmcommon.OutputPath = currDir
	}

	// Report files may contain sensitive path information from the monitored
	// process, so the output directory should not be accessible to other users.
	// Create it with owner-only access (0700) when it does not already exist.
	// If it already exists, do not silently change its permissions (the user
	// may have intentionally chosen a shared/existing directory); only warn
	// when the existing permissions are broader than owner-only.
	info, err := os.Stat(hmcommon.OutputPath)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(hmcommon.OutputPath, 0700); err != nil {
			fmt.Printf("health-monitor : failed to create output directory [%v]\n", err)
			log.Err("main::main : failed to create output directory [%v]", err)
			os.Exit(1)
		}
		// Re-stat to handle races where the directory is created by another
		// process between the initial Stat and MkdirAll (possibly with broader
		// permissions), so the permission check below is always applied.
		info, err = os.Stat(hmcommon.OutputPath)
	}
	if err != nil {
		fmt.Printf("health-monitor : failed to stat output directory [%v]\n", err)
		log.Err("main::main : failed to stat output directory [%v]", err)
		os.Exit(1)
	} else if !info.IsDir() {
		fmt.Printf("health-monitor : output path is not a directory [%s]\n", hmcommon.OutputPath)
		log.Err("main::main : output path is not a directory [%s]", hmcommon.OutputPath)
		os.Exit(1)
	} else if info.Mode().Perm()&0077 != 0 {
		log.Warn("main::main : output directory %v is accessible by other users (mode %#o); report files may contain sensitive path information", hmcommon.OutputPath, info.Mode().Perm())
	}

	log.Debug("Blobfuse2 Pid: %v \n"+
		"Blobfuse2 Stats poll interval: %v \n"+
		"Health Stats poll interval: %v \n"+
		"Cache Path: %v \n"+
		"Max cache size in MB: %v \n"+
		"Output path: %v",
		hmcommon.Pid, hmcommon.BfsPollInterval,
		hmcommon.ProcMonInterval, hmcommon.TempCachePath, hmcommon.MaxCacheSize, hmcommon.OutputPath)

	comps := getMonitors()

	for _, obj := range comps {
		go obj.Monitor() // nolint
	}

	// check if the pid of blobfuse2 is active
	if len(comps) > 0 {
		hmcommon.MonitorPid()
	}

	err = hminternal.CloseExporter()
	if err != nil {
		log.Err("main::main : Unable to close exporter [%v]", err)
	}

	log.Debug("Monitoring ended")
}

func init() {
	flag.StringVar(&ipcVersion, "ipc-version", monitoripc.Version, "Blobfuse2 statistics IPC protocol version")
	flag.StringVar(&hmcommon.Pid, "pid", "", "Pid of blobfuse2 process")
	flag.IntVar(&hmcommon.BfsPollInterval, "stats-poll-interval-sec", 10, "Blobfuse2 stats polling interval in seconds")
	flag.IntVar(&hmcommon.ProcMonInterval, "process-monitor-interval-sec", 30, "CPU, memory and network usage polling interval in seconds")
	flag.StringVar(&hmcommon.OutputPath, "output-path", "", "Path where output files will be created")

	flag.BoolVar(&hmcommon.NoBfsMon, "no-blobfuse2-stats", false, "Disable blobfuse2 stats polling")
	flag.BoolVar(&hmcommon.NoCpuProf, "no-cpu-profiler", false, "Disable CPU monitoring on blobfuse2 process")
	flag.BoolVar(&hmcommon.NoMemProf, "no-memory-profiler", false, "Disable memory monitoring on blobfuse2 process")
	flag.BoolVar(&hmcommon.NoNetProf, "no-network-profiler", false, "Disable network monitoring on blobfuse2 process")
	flag.BoolVar(&hmcommon.NoFileCacheMon, "no-file-cache-monitor", false, "Disable file cache directory monitor")

	flag.StringVar(&hmcommon.TempCachePath, "cache-path", "", "path to local disk cache")
	flag.Float64Var(&hmcommon.MaxCacheSize, "max-size-mb", 0, "maximum cache size allowed. Default - 0 (unlimited)")

	flag.BoolVar(&hmcommon.CheckVersion, "version", false, "Print the current version of health-monitor")
}
