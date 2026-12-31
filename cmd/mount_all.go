// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"

	"github.com/Azure/azure-storage-fuse/v2/component/azstorage"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v2"
)

type containerListingOptions struct {
	AllowList        []string `config:"container-allowlist"`
	DenyList         []string `config:"container-denylist"`
	blobfuse2BinPath string
}

var mountAllOpts containerListingOptions

var mountAllCmd = &cobra.Command{
	Use:        "all [path] <flags>",
	Short:      "Mounts all azure blob container for a given account as a filesystem",
	Long:       "Mounts all azure blob container for a given account as a filesystem",
	SuggestFor: []string{"mnta", "mout"},
	Args:       cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		mountAllOpts.blobfuse2BinPath = os.Args[0]
		options.MountPath = args[0]
		return processCommand()
	},

	ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return nil, cobra.ShellCompDirectiveDefault
	},
}

func processCommand() error {
	configFileExists := true

	if options.ConfigFile == "" {
		// Config file is not set in cli parameters
		// Blobfuse2 defaults to config.yaml in current directory
		// If the file does not exists then user might have configured required things in env variables
		// Fall back to defaults and let components fail if all required env variables are not set.
		_, err := os.Stat(common.DefaultConfigFilePath)
		if err != nil && os.IsNotExist(err) {
			configFileExists = false
		} else {
			options.ConfigFile = common.DefaultConfigFilePath
		}
	}

	if configFileExists {
		err := parseConfig()
		if err != nil {
			return err
		}
	}

	err := config.Unmarshal(&options)
	if err != nil {
		return fmt.Errorf("failed to unmarshal config [%s]", err.Error())
	}

	if common.ComponentInPipeline(options.Components, "distributed_cache") ||
		options.DistributedCache.isConfigured() {
		return fmt.Errorf("mount all isn't supported with distributed cache; mount each container separately")
	}

	if !config.IsSet("logging.file-path") {
		options.Logging.LogFilePath = common.DefaultLogFilePath
	}

	if !config.IsSet("logging.level") {
		options.Logging.LogLevel = "LOG_WARNING"
	}

	err = options.validateWithWorkDir(true, configFileExists)
	if err != nil {
		return err
	}

	var logLevel common.LogLevel
	err = logLevel.Parse(options.Logging.LogLevel)
	if err != nil {
		return fmt.Errorf("invalid log level [%s]", err.Error())
	}

	err = log.SetDefaultLogger(options.Logging.Type, common.LogConfig{
		FilePath:    options.Logging.LogFilePath,
		MaxFileSize: options.Logging.MaxLogFileSize,
		FileCount:   options.Logging.LogFileCount,
		Level:       logLevel,
		TimeTracker: options.Logging.TimeTracker,
		LogCompress: options.Logging.LogCompress,
	})

	if err != nil {
		return fmt.Errorf("failed to initialize logger [%s]", err.Error())
	}

	if !disableVersionCheck {
		err := VersionCheck()
		if err != nil {
			log.Err("%s", err.Error())
		}
	}

	config.Set("mount-path", options.MountPath)

	// Add this flag in config map so that other components be aware that we are running
	// in 'mount all' command mode. This is used by azstorage component for certain config checks
	config.SetBool("mount-all-containers", true)

	log.Crit("Starting Blobfuse2 Mount All: %s", common.Blobfuse2Version)
	log.Crit("Logging level set to : %s", logLevel.String())

	// Get allowlist/denylist containers from the config
	err = config.UnmarshalKey("mountall", &mountAllOpts)
	if err != nil {
		log.Warn("mount all: mountall config error (invalid config attributes) [%s]\n", err.Error())
	}

	// Validate config is to be secured on write or not
	if options.PassPhrase == "" {
		options.PassPhrase = os.Getenv(SecureConfigEnvName)
	}

	if options.SecureConfig && options.PassPhrase == "" {
		return fmt.Errorf("key not provided to decrypt config file")
	}

	containerList, err := getContainerList()
	if err != nil {
		return err
	}

	if len(containerList) > 0 {
		containerList = filterAllowedContainerList(containerList)
		err = mountAllContainers(containerList, options.ConfigFile, options.MountPath, configFileExists)
		if err != nil {
			return err
		}
	} else {
		fmt.Println("No containers to mount from this account")
	}
	return nil
}

// getContainerList : Get list of containers from storage account
func getContainerList() ([]string, error) {
	var containerList []string

	// Create AzStorage component to get container list
	azComponent := &azstorage.AzStorage{}
	azComponent.SetName("azstorage")
	azComponent.SetNextComponent(nil)

	// Configure AzStorage component
	err := azComponent.Configure(true)
	if err != nil {
		return nil, fmt.Errorf("failed to configure AzureStorage object [%s]", err.Error())
	}

	//  Start AzStorage the component so that credentials are verified
	err = azComponent.Start(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to initialize AzureStorage object [%s]", err.Error())
	}

	// Get the list of containers from the component
	containerList, err = azComponent.ListContainers()
	if err != nil {
		return nil, fmt.Errorf("failed to get container list from storage [%s]", err.Error())
	}

	// Stop the azStorage component as its no more needed now
	_ = azComponent.Stop()
	return containerList, nil
}

// FiterAllowedContainer : Filter which containers are allowed to be mounted
func filterAllowedContainerList(containers []string) []string {
	allowListing := len(mountAllOpts.AllowList) > 0

	// Convert the entire container list into a map
	var filterContainer = make(map[string]bool)
	for _, container := range containers {
		filterContainer[container] = !allowListing
	}

	// Now based on allow or deny list mark the containers
	if allowListing {
		// Only containers in this list shall be allowed
		for _, container := range mountAllOpts.AllowList {
			_, found := filterContainer[container]
			if found {
				filterContainer[container] = true
			}
		}
	} else {
		// Containers in this list shall not be allowed
		for _, container := range mountAllOpts.DenyList {
			_, found := filterContainer[container]
			if found {
				filterContainer[container] = false
			}
		}
	}

	// Consolidate only containers that are allowed now
	var filterList []string
	for container, allowed := range filterContainer {
		if allowed {
			filterList = append(filterList, container)
		}
	}

	return filterList
}

// mountAllContainers : Iterate allowed container list and create config file and mount path for them
func mountAllContainers(containerList []string, configFile string, mountPath string, configFileExists bool) error {
	// Now iterate filtered container list and prepare mount path, temp path, and config file for them
	fileCachePath := ""
	_ = config.UnmarshalKey("file_cache.path", &fileCachePath)

	usesFileCache := common.ComponentInPipeline(options.Components, "file_cache")
	if !configFileExists || len(options.Components) == 0 {
		usesFileCache = options.defaultMountCache() == "file_cache"
	}
	strictCachePath := false
	if usesFileCache && !options.BlockCache && !options.Preload {
		var cleanupOnStart, fileCacheCleanupOnStart bool
		if err := config.UnmarshalKey("cleanup-on-start", &cleanupOnStart); err != nil {
			return fmt.Errorf("read cleanup-on-start: %w", err)
		}
		if err := config.UnmarshalKey("file_cache.cleanup-on-start", &fileCacheCleanupOnStart); err != nil {
			return fmt.Errorf("read file_cache.cleanup-on-start: %w", err)
		}
		strictCachePath = (cleanupOnStart || fileCacheCleanupOnStart) && fileCachePath != ""
		if strictCachePath {
			if err := validateMountAllCleanupPath(fileCachePath); err != nil {
				return fmt.Errorf("invalid file-cache path for startup cleanup: %w", err)
			}
		}
	}

	// Generate slice containing all the argument which we need to pass to each mount command
	cliParams := buildCliParamForMount()
	cachePathArg := len(cliParams)
	if !configFileExists {
		cliParams = append(cliParams, "")
	}

	// Change the config file name per container
	ext := filepath.Ext(configFile)
	if ext == SecureConfigExtension {
		ext = ".yaml"
	}

	// During mount all some extra config were set, we need to reset those now
	viper.Set("mount-all-containers", nil)

	var configFileName string
	if configFileExists {
		workDir, err := expandConfigWorkDir(common.DefaultWorkDir)
		if err != nil {
			return fmt.Errorf("invalid work directory for generated configs: %w", err)
		}
		configFileName = filepath.Join(workDir, "config")
	}

	failCount := 0
	for _, container := range containerList {
		contMountPath := filepath.Join(mountPath, container)
		contConfigFile := configFileName + "_" + container + ext
		contCachePath := filepath.Join(fileCachePath, container)
		if strictCachePath {
			// Keep the original references for the child to expand once, before cleaning the path.
			contCachePath = fileCachePath + string(filepath.Separator) + container
		}

		if options.SecureConfig {
			contConfigFile = contConfigFile + SecureConfigExtension
		}

		if _, err := os.Stat(contMountPath); os.IsNotExist(err) {
			err = os.MkdirAll(contMountPath, 0777)
			if err != nil {
				fmt.Printf("Failed to create directory %s : %s\n", contMountPath, err.Error())
			}
		}

		// NOTE : Add all the configs that need replacement based on container here
		cliParams[1] = contMountPath

		// If next instance is not mounted in background then mountall will hang up hence always mount in background
		if configFileExists {
			viper.Set("mount-path", contMountPath)
			viper.Set("foreground", false)
			viper.Set("azstorage.container", container)
			viper.Set("file_cache.path", contCachePath)

			// Create config file with container specific configs
			err := writeConfigFile(contConfigFile)
			if err != nil {
				return err
			}
			cliParams[2] = "--config-file=" + contConfigFile
		} else {
			cliParams[2] = "--foreground=false"
			updateCliParams(&cliParams, "container-name", container)
			cliParams[cachePathArg] = "--tmp-path=" + contCachePath
		}

		// Now that we have mount path and config file for this container fire a mount command for this one
		fmt.Println("Mounting container :", container, "to path ", contMountPath)
		cmd := exec.Command(mountAllOpts.blobfuse2BinPath, cliParams...)

		var errb bytes.Buffer
		cmd.Stderr = &errb
		cliOut, err := cmd.Output()
		fmt.Println(string(cliOut))

		if err != nil {
			fmt.Printf("Failed to mount container %s : %s\n", container, errb.String())
			failCount++
		}
	}

	fmt.Printf("%d of %d containers were successfully mounted\n", (len(containerList) - failCount), len(containerList))
	return nil
}

func validateMountAllCleanupPath(path string) error {
	expanded, err := common.ExpandPathForCleanup(path)
	if err != nil {
		return err
	}
	// Joining the container used to clean the base path before expansion.
	if cleaned := filepath.Clean(path); cleaned != path {
		if cleaned == "~" {
			// Appending a container would make this a home-relative path.
			cleaned = "~/"
		}
		expandedAfterClean, err := common.ExpandPathForCleanup(cleaned)
		if err != nil {
			return err
		}
		if expanded != expandedAfterClean {
			return fmt.Errorf("ambiguous cache path: expanding environment variables before simplifying the path selects a different directory; use an explicit cache path")
		}
	}
	return nil
}

func updateCliParams(cliParams *[]string, key string, val string) {
	for i := 3; i < len(*cliParams); i++ {
		if strings.Contains((*cliParams)[i], "--"+key) {
			(*cliParams)[i] = "--" + key + "=" + val
			return
		}
	}
	*cliParams = append(*cliParams, "--"+key+"="+val)
}

func writeConfigFile(contConfigFile string) error {
	if options.SecureConfig {
		allConf := viper.AllSettings()
		confStream, err := yaml.Marshal(allConf)
		if err != nil {
			return fmt.Errorf("failed to marshall yaml content")
		}

		cipherText, err := common.EncryptData(confStream, []byte(options.PassPhrase))
		if err != nil {
			return fmt.Errorf("failed to encrypt yaml content [%s]", err.Error())
		}

		err = writePrivateConfig(contConfigFile, false, func(w io.Writer) error {
			_, err := w.Write(cipherText)
			return err
		})
		if err != nil {
			return fmt.Errorf("failed to write encrypted file: %w", err)
		}
	} else {
		err := writePrivateConfig(contConfigFile, false, func(w io.Writer) error {
			// Match WriteConfigAs's use of the output extension to select the format.
			if ext := filepath.Ext(contConfigFile); ext != "" {
				viper.SetConfigType(ext[1:])
			}
			return viper.WriteConfigTo(w)
		})
		if err != nil {
			return fmt.Errorf("failed to write config file: %w", err)
		}
	}
	return nil
}

func buildCliParamForMount() []string {
	var cliParam []string

	cliParam = append(cliParam, "mount")
	cliParam = append(cliParam, "<mount-path>")
	cliParam = append(cliParam, "--config-file=<conf_file>")
	args := os.Args[4:]
	for i := 0; i < len(args); i++ {
		opt := args[i]
		// The parent has already read the base path. Forwarding it would override
		// the per-container path in the generated config or child flags.
		switch {
		case opt == "--tmp-path":
			i++
			continue
		case strings.HasPrefix(opt, "--tmp-path="):
			continue
		}
		if !ignoreCliParam(opt) {
			cliParam = append(cliParam, opt)
		}
	}
	cliParam = append(cliParam, "--disable-version-check=true")

	return cliParam
}

func ignoreCliParam(opt string) bool {
	return strings.HasPrefix(opt, "--config-file")
}
