// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMountAllRejectsDistributedCache(t *testing.T) {
	const discovery = "distributed_cache:\n  discovery-endpoint: discovery:9065\n"
	const discoveryFlag = "--distributed-cache-discovery-endpoint=discovery:9065"

	tests := []struct {
		name          string
		yaml          string
		args          []string
		env           string
		serverList    string
		configFile    bool
		defaultConfig bool
		secure        bool
		allowed       bool
	}{
		{name: "components", yaml: "components: [libfuse, distributed_cache, azstorage]\n", configFile: true},
		{name: "discovery YAML", yaml: discovery, configFile: true},
		{name: "default config file", yaml: discovery, configFile: true, defaultConfig: true},
		{name: "read-only config", yaml: "read-only: true\n" + discovery, configFile: true},
		{name: "server list YAML", yaml: "distributed_cache:\n  server-list: cache:9065\n", configFile: true},
		{name: "discovery CLI with config", args: []string{discoveryFlag}, configFile: true},
		{name: "discovery environment with config", env: "discovery:9065", configFile: true},
		{name: "server list environment with config", serverList: "cache:9065", configFile: true},
		{name: "encrypted config", yaml: discovery, configFile: true, secure: true},
		{name: "discovery CLI without config", args: []string{discoveryFlag}},
		{name: "discovery environment without config", env: "discovery:9065"},
		{name: "server list environment without config", serverList: "cache:9065"},
		{name: "conflicting file cache config", yaml: discovery + "file_cache:\n  path: /user-cache\n", configFile: true},
		{name: "conflicting tmp path", args: []string{discoveryFlag, "--tmp-path=/user-cache"}},
		{name: "file cache config allowed", yaml: "components: [libfuse, file_cache, azstorage]\n", configFile: true, allowed: true},
		{name: "file cache CLI allowed", args: []string{"--tmp-path=/user-cache"}, allowed: true},
		{name: "empty discovery allowed", args: []string{"--distributed-cache-discovery-endpoint="}, allowed: true},
		{name: "tuning alone allowed", yaml: "distributed_cache:\n  block-size-mb: 32\n", configFile: true, allowed: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldOptions := options
			resetMountCLIFlags()
			t.Cleanup(func() {
				resetMountCLIFlags()
				options = oldOptions
			})
			t.Setenv("DISTRIBUTED_CACHE_DISCOVERY_ENDPOINT", tc.env)
			if tc.env == "" {
				require.NoError(t, os.Unsetenv("DISTRIBUTED_CACHE_DISCOVERY_ENDPOINT"))
			}
			t.Setenv("DISTRIBUTED_CACHE_SERVER_LIST", tc.serverList)
			if tc.serverList == "" {
				require.NoError(t, os.Unsetenv("DISTRIBUTED_CACHE_SERVER_LIST"))
			}

			t.Chdir(t.TempDir())
			options = mountOptions{}
			if tc.configFile {
				options.ConfigFile = "input.yaml"
				if tc.defaultConfig {
					options.ConfigFile = common.DefaultConfigFilePath
				}
				data := []byte(tc.yaml)
				if tc.secure {
					options.ConfigFile += SecureConfigExtension
					options.PassPhrase = "1234567890123456"
					var err error
					data, err = common.EncryptData(data, []byte(options.PassPhrase))
					require.NoError(t, err)
				}
				require.NoError(t, os.WriteFile(options.ConfigFile, data, 0600))
				if tc.defaultConfig {
					options.ConfigFile = ""
				}
			}
			require.NoError(t, mountCmd.PersistentFlags().Parse(tc.args))

			err := processCommand()
			if tc.allowed {
				require.EqualError(t, err, "mount path not provided", "ordinary mounts must reach normal validation")
			} else {
				require.EqualError(t, err, "mount all isn't supported with distributed cache; mount each container separately")
			}
			assert.False(t, config.IsSet("mount-all-containers"), "reject before container listing and child generation")
		})
	}
}

func TestMountAllContainersFileCacheChildConfiguration(t *testing.T) {
	tests := []struct {
		name        string
		ext         string
		secure      bool
		cleanup     bool
		cliOverride bool
		homeBase    string
	}{
		{name: "config file", ext: ".yaml"},
		{name: "JSON config file", ext: ".json"},
		{name: "encrypted config file", ext: ".yaml", secure: true},
		{name: "CLI only"},
		{name: "config file with cleanup", ext: ".yaml", cleanup: true},
		{name: "CLI only with cleanup", cleanup: true},
		{name: "config file with repeated CLI override", ext: ".yaml", cleanup: true, cliOverride: true},
		{name: "CLI only with repeated temp path", cleanup: true, cliOverride: true},
		{name: "home root from config", ext: ".yaml", cleanup: true, homeBase: "~/"},
		{name: "home root after simplification from CLI", cleanup: true, homeBase: "~/cache/.."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldOptions, oldMountAllOpts := options, mountAllOpts
			oldArgs, oldWorkDir := os.Args, common.DefaultWorkDir
			resetMountCLIFlags()
			t.Cleanup(func() {
				resetMountCLIFlags()
				options, mountAllOpts = oldOptions, oldMountAllOpts
				os.Args, common.DefaultWorkDir = oldArgs, oldWorkDir
			})

			workDir := privateTestDir(t)
			common.DefaultWorkDir = workDir
			t.Setenv("BLOBFUSE_MOUNT_ALL_TEST_ARGS", workDir)
			executable := filepath.Join(workDir, "capture-mount")
			require.NoError(t, os.WriteFile(executable, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$BLOBFUSE_MOUNT_ALL_TEST_ARGS/${2##*/}\"\n"), 0700))
			mountAllOpts.blobfuse2BinPath = executable
			options = mountOptions{SecureConfig: tc.secure, PassPhrase: "1234567890123456"}
			mountPath := filepath.Join(workDir, "mounts")
			os.Args = []string{"blobfuse2", "mount", "all", mountPath}
			configFile := ""
			cachePath := "/user-cache"
			var mountFlags []string
			if tc.cleanup {
				cachePath = "${BLOBFUSE_MOUNT_ALL_CACHE}/cache"
				t.Setenv("BLOBFUSE_MOUNT_ALL_CACHE", filepath.Join(workDir, "$literal"))
				if tc.ext != "" && !tc.cliOverride {
					viper.Set("file_cache.cleanup-on-start", true)
				} else {
					mountFlags = append(mountFlags, "--cleanup-on-start=true")
				}
			}
			if tc.homeBase != "" {
				t.Setenv("HOME", workDir)
				cachePath = tc.homeBase
			}
			if tc.ext != "" {
				configFile = "input" + tc.ext
				if tc.cliOverride {
					require.NoError(t, config.ReadConfigFromReader(strings.NewReader("file_cache:\n  path: /config-cache\n")))
				} else {
					viper.Set("file_cache.path", cachePath)
				}
				legacy := filepath.Join(workDir, "config_photos"+tc.ext)
				if tc.secure {
					legacy += SecureConfigExtension
				}
				require.NoError(t, os.WriteFile(legacy, []byte("old contents"), 0600))
				require.NoError(t, os.Chmod(legacy, 0644))
			}
			if tc.cliOverride {
				mountFlags = append(mountFlags, "--tmp-path=/discarded-cache", "--tmp-path", cachePath)
			} else if tc.ext == "" {
				mountFlags = append(mountFlags, "--tmp-path="+cachePath)
			}
			require.NoError(t, mountCmd.PersistentFlags().Parse(mountFlags))
			os.Args = append(os.Args, mountFlags...)
			containers := []string{"photos", "videos"}
			require.NoError(t, mountAllContainers(containers, configFile, mountPath, configFile != ""))

			for _, container := range containers {
				data, err := os.ReadFile(filepath.Join(workDir, container))
				require.NoError(t, err)
				args := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
				require.GreaterOrEqual(t, len(args), 3)
				assert.Equal(t, "mount", args[0])
				assert.Equal(t, filepath.Join(mountPath, container), args[1])
				assert.DirExists(t, args[1])
				assert.Contains(t, args, "--disable-version-check=true")
				var cacheArgs []string
				for _, arg := range args {
					if arg == "--tmp-path" || strings.HasPrefix(arg, "--tmp-path=") {
						cacheArgs = append(cacheArgs, arg)
					}
				}

				wantCachePath := filepath.Join(cachePath, container)
				if tc.homeBase != "" {
					wantCachePath = cachePath + "/" + container
				}
				if configFile != "" {
					assert.Empty(t, cacheArgs)
					childPath := filepath.Join(workDir, "config_"+container+tc.ext)
					if tc.secure {
						childPath += SecureConfigExtension
					}
					assert.Equal(t, "--config-file="+childPath, args[2])
					info, err := os.Stat(childPath)
					require.NoError(t, err)
					assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
					data, err := os.ReadFile(childPath)
					require.NoError(t, err)
					if tc.secure {
						data, err = common.DecryptData(data, []byte("1234567890123456"))
						require.NoError(t, err)
					}
					childConfig := viper.New()
					childConfig.SetConfigType(tc.ext[1:])
					require.NoError(t, childConfig.ReadConfig(strings.NewReader(string(data))))
					assert.Equal(t, args[1], childConfig.GetString("mount-path"))
					assert.Equal(t, container, childConfig.GetString("azstorage.container"))
					assert.False(t, childConfig.GetBool("foreground"))
					assert.Equal(t, wantCachePath, childConfig.GetString("file_cache.path"))
				} else {
					assert.Equal(t, "--foreground=false", args[2])
					assert.Contains(t, args, "--container-name="+container)
					assert.Equal(t, []string{"--tmp-path=" + wantCachePath}, cacheArgs)
				}
				if tc.cliOverride {
					assert.NotContains(t, args, cachePath, "do not forward the separate flag value")
					assert.Contains(t, args, "--cleanup-on-start=true")
				}
				if tc.homeBase != "" {
					expanded, err := common.ExpandPathForCleanup(wantCachePath)
					require.NoError(t, err)
					assert.Equal(t, filepath.Join(workDir, container), expanded)
				}
			}
		})
	}
}

func TestMountAllCleanupPathValidation(t *testing.T) {
	const tail = "$BLOBFUSE_MOUNT_ALL_INSTANCE/../cache"
	for _, tc := range []struct {
		name       string
		cachePath  string
		configFile string
		components []string
		blockCache bool
		preload    bool
		wantErr    bool
	}{
		{name: "home path in config", cachePath: "~/" + tail, configFile: "input.yaml", wantErr: true},
		{name: "home path from flags", cachePath: "~/" + tail, wantErr: true},
		{name: "absolute path in config", cachePath: "/srv/" + tail, configFile: "input.yaml", wantErr: true},
		{name: "relative path from flags", cachePath: tail, wantErr: true},
		{name: "block cache in config", cachePath: "~/" + tail, configFile: "input.yaml", components: []string{"libfuse", "block_cache", "azstorage"}},
		{name: "xload in config", cachePath: "~/" + tail, configFile: "input.yaml", components: []string{"libfuse", "xload", "azstorage"}},
		{name: "block cache override", cachePath: "~/" + tail, configFile: "input.yaml", components: []string{"libfuse", "file_cache", "azstorage"}, blockCache: true},
		{name: "preload with no config", cachePath: "~/" + tail, preload: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldOptions, oldMountAllOpts := options, mountAllOpts
			oldArgs, oldWorkDir := os.Args, common.DefaultWorkDir
			resetMountCLIFlags()
			t.Cleanup(func() {
				resetMountCLIFlags()
				options, mountAllOpts = oldOptions, oldMountAllOpts
				os.Args, common.DefaultWorkDir = oldArgs, oldWorkDir
			})
			t.Setenv("HOME", t.TempDir())
			t.Setenv("BLOBFUSE_MOUNT_ALL_INSTANCE", "tenant/node")
			mountPath := t.TempDir()
			options = mountOptions{Components: tc.components, BlockCache: tc.blockCache, Preload: tc.preload}
			mountAllOpts.blobfuse2BinPath = "/bin/true"
			common.DefaultWorkDir = privateTestDir(t)
			os.Args = []string{"blobfuse2", "mount", "all", mountPath}

			if tc.configFile != "" {
				viper.Set("file_cache.path", tc.cachePath)
				viper.Set("file_cache.cleanup-on-start", true)
			} else {
				require.NoError(t, mountCmd.PersistentFlags().Parse([]string{
					"--tmp-path=" + tc.cachePath, "--cleanup-on-start=true",
				}))
			}

			err := mountAllContainers([]string{"photos"}, tc.configFile, mountPath, tc.configFile != "")
			if tc.wantErr {
				require.ErrorContains(t, err, "invalid file-cache path for startup cleanup: ambiguous cache path")
				assert.NoDirExists(t, filepath.Join(mountPath, "photos"))
			} else {
				require.NoError(t, err)
				assert.DirExists(t, filepath.Join(mountPath, "photos"))
			}
		})
	}
}

func TestWriteConfigFileRejectsSymlink(t *testing.T) {
	oldOptions := options
	t.Cleanup(func() { options = oldOptions })
	options = mountOptions{}

	dir := privateTestDir(t)
	target := filepath.Join(dir, "original")
	require.NoError(t, os.WriteFile(target, []byte("unchanged"), 0600))
	output := filepath.Join(dir, "config_photos.yaml")
	require.NoError(t, os.Symlink(target, output))

	require.ErrorContains(t, writeConfigFile(output), "expected a regular file owned by the current user")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "unchanged", string(data))
}
