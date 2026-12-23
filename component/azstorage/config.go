// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/vibhansa-msft/blobfilter"

	"github.com/JeffreyRichter/enum/enum"
)

// AuthType Enum
type AuthType int

var EAuthType = AuthType(0).INVALID_AUTH()

func (AuthType) INVALID_AUTH() AuthType {
	return AuthType(0)
}

func (AuthType) KEY() AuthType {
	return AuthType(1)
}

func (AuthType) SAS() AuthType {
	return AuthType(2)
}

func (AuthType) SPN() AuthType {
	return AuthType(3)
}

func (AuthType) MSI() AuthType {
	return AuthType(4)
}

func (AuthType) AZCLI() AuthType {
	return AuthType(5)
}

func (AuthType) WORKLOADIDENTITY() AuthType {
	return AuthType(6)
}

func (a AuthType) String() string {
	return enum.StringInt(a, reflect.TypeOf(a))
}

func (a *AuthType) Parse(s string) error {
	enumVal, err := enum.ParseInt(reflect.TypeOf(a), s, true, false)
	if enumVal != nil {
		*a = enumVal.(AuthType)
	}
	return err
}

// AccountType Enum
type AccountType int

var EAccountType = AccountType(0).INVALID_ACC()

func (a AccountType) INVALID_ACC() AccountType {
	return AccountType(0)
}

func (a AccountType) BLOCK() AccountType {
	return AccountType(1)
}

func (a AccountType) ADLS() AccountType {
	return AccountType(2)
}

func (a AccountType) String() string {
	return enum.StringInt(a, reflect.TypeOf(a))
}

func (a *AccountType) Parse(s string) error {
	enumVal, err := enum.ParseInt(reflect.TypeOf(a), s, true, false)
	if enumVal != nil {
		*a = enumVal.(AccountType)
	}
	return err
}

// default value for maximum results returned by a list API call
const DefaultMaxResultsForList int32 = 2

// Environment variable names
// Here we are not reading MSI_ENDPOINT and MSI_SECRET as they are read by go-sdk directly
// https://github.com/Azure/go-autorest/blob/a46566dfcbdc41e736295f94e9f690ceaf50094a/autorest/adal/token.go#L788
// newServicePrincipalTokenFromMSI : reads them directly from env
const (
	EnvAzStorageAccount                  = "AZURE_STORAGE_ACCOUNT"
	EnvAzStorageAccountType              = "AZURE_STORAGE_ACCOUNT_TYPE"
	EnvAzStorageAccessKey                = "AZURE_STORAGE_ACCESS_KEY"
	EnvAzStorageSasToken                 = "AZURE_STORAGE_SAS_TOKEN"
	EnvAzStorageIdentityClientId         = "AZURE_STORAGE_IDENTITY_CLIENT_ID"
	EnvAzStorageIdentityResourceId       = "AZURE_STORAGE_IDENTITY_RESOURCE_ID"
	EnvAzStorageIdentityObjectId         = "AZURE_STORAGE_IDENTITY_OBJECT_ID"
	EnvAzStorageSpnTenantId              = "AZURE_STORAGE_SPN_TENANT_ID"
	EnvAzStorageSpnClientId              = "AZURE_STORAGE_SPN_CLIENT_ID"
	EnvAzStorageSpnClientSecret          = "AZURE_STORAGE_SPN_CLIENT_SECRET"
	EnvAzStorageSpnOAuthTokenFilePath    = "AZURE_OAUTH_TOKEN_FILE"
	EnvAzStorageSpnWorkloadIdentityToken = "WORKLOAD_IDENTITY_TOKEN"
	EnvAzStorageAadEndpoint              = "AZURE_STORAGE_AAD_ENDPOINT"
	EnvAzStorageAuthType                 = "AZURE_STORAGE_AUTH_TYPE"
	EnvAzStorageBlobEndpoint             = "AZURE_STORAGE_BLOB_ENDPOINT"
	EnvAzStorageAccountContainer         = "AZURE_STORAGE_ACCOUNT_CONTAINER"
	EnvAzAuthResource                    = "AZURE_STORAGE_AUTH_RESOURCE"
	EnvAzStorageCpkEncryptionKey         = "AZURE_STORAGE_CPK_ENCRYPTION_KEY"
	EnvAzStorageCpkEncryptionKeySha256   = "AZURE_STORAGE_CPK_ENCRYPTION_KEY_SHA256"
	EnvAzUserAssertion                   = "AZURE_STORAGE_USER_ASSERTION"
)

type AzStorageOptions struct {
	AccountType             string `config:"type" yaml:"type,omitempty"`
	UseHTTP                 bool   `config:"use-http" yaml:"use-http,omitempty"`
	AccountName             string `config:"account-name" yaml:"account-name,omitempty"`
	AccountKey              string `config:"account-key" yaml:"account-key,omitempty"`
	SaSKey                  string `config:"sas" yaml:"sas,omitempty"`
	ApplicationID           string `config:"appid" yaml:"appid,omitempty"`
	ResourceID              string `config:"resid" yaml:"resid,omitempty"`
	ObjectID                string `config:"objid" yaml:"objid,omitempty"`
	TenantID                string `config:"tenantid" yaml:"tenantid,omitempty"`
	ClientID                string `config:"clientid" yaml:"clientid,omitempty"`
	ClientSecret            string `config:"clientsecret" yaml:"clientsecret,omitempty"`
	OAuthTokenFilePath      string `config:"oauth-token-path" yaml:"oauth-token-path,omitempty"`
	WorkloadIdentityToken   string `config:"workload-identity-token" yaml:"workload-identity-token,omitempty"`
	ActiveDirectoryEndpoint string `config:"aadendpoint" yaml:"aadendpoint,omitempty"`
	Endpoint                string `config:"endpoint" yaml:"endpoint,omitempty"`
	AuthMode                string `config:"mode" yaml:"mode,omitempty"`
	Container               string `config:"container" yaml:"container,omitempty"`
	PrefixPath              string `config:"subdirectory" yaml:"subdirectory,omitempty"`
	BlockSize               int64  `config:"block-size-mb" yaml:"block-size-mb,omitempty"`
	MaxConcurrency          uint16 `config:"max-concurrency" yaml:"max-concurrency,omitempty"`
	DefaultTier             string `config:"tier" yaml:"tier,omitempty"`
	CancelListForSeconds    uint16 `config:"block-list-on-mount-sec" yaml:"block-list-on-mount-sec,omitempty"`
	MaxRetries              int32  `config:"max-retries" yaml:"max-retries,omitempty"`
	MaxTimeout              int32  `config:"max-retry-timeout-sec" yaml:"max-retry-timeout-sec,omitempty"`
	BackoffTime             int32  `config:"retry-backoff-sec" yaml:"retry-backoff-sec,omitempty"`
	MaxRetryDelay           int32  `config:"max-retry-delay-sec" yaml:"max-retry-delay-sec,omitempty"`
	HttpProxyAddress        string `config:"http-proxy" yaml:"http-proxy,omitempty"`
	HttpsProxyAddress       string `config:"https-proxy" yaml:"https-proxy,omitempty"`
	FailUnsupportedOp       bool   `config:"fail-unsupported-op" yaml:"fail-unsupported-op,omitempty"`
	AuthResourceString      string `config:"auth-resource" yaml:"auth-resource,omitempty"`
	UpdateMD5               bool   `config:"update-md5" yaml:"update-md5"`
	ValidateMD5             bool   `config:"validate-md5" yaml:"validate-md5"`
	VirtualDirectory        bool   `config:"virtual-directory" yaml:"virtual-directory"`
	MaxResultsForList       int32  `config:"max-results-for-list" yaml:"max-results-for-list"`
	DisableCompression      bool   `config:"disable-compression" yaml:"disable-compression"`
	Telemetry               string `config:"telemetry" yaml:"telemetry"`
	HonourACL               bool   `config:"honour-acl" yaml:"honour-acl"`
	CPKEnabled              bool   `config:"cpk-enabled" yaml:"cpk-enabled"`
	CPKEncryptionKey        string `config:"cpk-encryption-key" yaml:"cpk-encryption-key"`
	CPKEncryptionKeySha256  string `config:"cpk-encryption-key-sha256" yaml:"cpk-encryption-key-sha256"`
	PreserveACL             bool   `config:"preserve-acl" yaml:"preserve-acl"`
	Filter                  string `config:"filter" yaml:"filter"`
	UserAssertion           string `config:"user-assertion" yaml:"user-assertions"`
	CapMbpsRead             int64  `config:"cap-mbps-read" yaml:"cap-mbps-read"`
	CapIOps                 int64  `config:"cap-iops" yaml:"cap-iops"`
	// Skip the proactive Blob/DFS authentication-validation REST calls made during mount.
	// Authentication itself is unchanged. Default false.
	SkipMountValidation bool `config:"skip-mount-validation" yaml:"skip-mount-validation,omitempty"`

	// v1 support
	UseAdls        bool   `config:"use-adls" yaml:"-"`
	UseHTTPS       bool   `config:"use-https" yaml:"-"`
	SetContentType bool   `config:"set-content-type" yaml:"-"`
	CaCertFile     string `config:"ca-cert-file" yaml:"-"`
}

// RegisterEnvVariables : Register environment varilables
func RegisterEnvVariables() {
	config.BindEnv("azstorage.account-name", EnvAzStorageAccount)
	config.BindEnv("azstorage.type", EnvAzStorageAccountType)

	config.BindEnv("azstorage.account-key", EnvAzStorageAccessKey)

	config.BindEnv("azstorage.sas", EnvAzStorageSasToken)

	config.BindEnv("azstorage.appid", EnvAzStorageIdentityClientId)
	config.BindEnv("azstorage.resid", EnvAzStorageIdentityResourceId)

	config.BindEnv("azstorage.tenantid", EnvAzStorageSpnTenantId)
	config.BindEnv("azstorage.clientid", EnvAzStorageSpnClientId)
	config.BindEnv("azstorage.clientsecret", EnvAzStorageSpnClientSecret)
	config.BindEnv("azstorage.oauth-token-path", EnvAzStorageSpnOAuthTokenFilePath)
	config.BindEnv("azstorage.workload-identity-token", EnvAzStorageSpnWorkloadIdentityToken)

	config.BindEnv("azstorage.objid", EnvAzStorageIdentityObjectId)

	config.BindEnv("azstorage.aadendpoint", EnvAzStorageAadEndpoint)

	config.BindEnv("azstorage.endpoint", EnvAzStorageBlobEndpoint)

	config.BindEnv("azstorage.mode", EnvAzStorageAuthType)

	config.BindEnv("azstorage.container", EnvAzStorageAccountContainer)

	config.BindEnv("azstorage.auth-resource", EnvAzAuthResource)

	config.BindEnv("azstorage.cpk-encryption-key", EnvAzStorageCpkEncryptionKey)
	config.BindEnv("azstorage.cpk-encryption-key-sha256", EnvAzStorageCpkEncryptionKeySha256)

	config.BindEnv("azstorage.user-assertion", EnvAzUserAssertion)
}

//    ----------- Config Parsing and Validation  ---------------

// formatEndpointProtocol : add the protocol and missing "/" at the end to the endpoint
func formatEndpointProtocol(endpoint string, http bool) string {
	correctedEndpoint := endpoint

	// If the pvtEndpoint does not have protocol mentioned in front, pvtEndpoint parsing will fail while
	// creating URI also the string shall end with "/"
	if correctedEndpoint != "" {
		if !strings.HasPrefix(correctedEndpoint, "https://") && !strings.HasPrefix(correctedEndpoint, "http://") {
			if http {
				correctedEndpoint = "http://" + correctedEndpoint
			} else {
				correctedEndpoint = "https://" + correctedEndpoint
			}
		}

		if correctedEndpoint[len(correctedEndpoint)-1] != '/' {
			correctedEndpoint = correctedEndpoint + "/"
		}
	}

	return correctedEndpoint
}

// formatEndpointAccountType : format the endpoint to match the account type
func formatEndpointAccountType(endpoint string, account AccountType) string {
	// TODO : Modify this method when file share support is merged
	correctedEndpoint := endpoint
	if strings.Contains(correctedEndpoint, ".blob.") {
		if account == EAccountType.ADLS() {
			correctedEndpoint = strings.Replace(correctedEndpoint, ".blob.", ".dfs.", 1)
		}
	} else if strings.Contains(correctedEndpoint, ".dfs.") {
		if account == EAccountType.BLOCK() {
			correctedEndpoint = strings.Replace(correctedEndpoint, ".dfs.", ".blob.", 1)
		}
	}

	return correctedEndpoint
}

func validateMsiConfig(opt AzStorageOptions) error {
	v := make(map[string]bool, 3)
	if opt.ApplicationID != "" {
		v[opt.ApplicationID] = true
	}
	if opt.ObjectID != "" {
		v[opt.ObjectID] = true
	}
	if opt.ResourceID != "" {
		v[opt.ResourceID] = true
	}
	if len(v) > 1 {
		return errors.New("client ID, object ID and MSI resource ID are mutually exclusive and zero or one of the inputs need to be provided")
	}
	return nil
}

// ParseAndValidateConfig : Parse and validate config
func ParseAndValidateConfig(az *AzStorage, opt AzStorageOptions) error {
	log.Trace("ParseAndValidateConfig : Parsing config")

	// Validate account name is present or not
	if opt.AccountName == "" {
		return errors.New("account name not provided")
	}
	az.stConfig.authConfig.AccountName = opt.AccountName
	// Mount-time only. Later filesystem operations still use the configured credentials.
	az.stConfig.skipMountValidation = opt.SkipMountValidation

	// Validate account type property
	if opt.AccountType == "" {
		if opt.SkipMountValidation && !config.IsSet(compName+".use-adls") {
			return errors.New("account type must be explicitly provided when skip-mount-validation is enabled")
		}
		opt.AccountType = "block"
	}

	if config.IsSet(compName + ".use-adls") {
		if opt.UseAdls {
			az.stConfig.authConfig.AccountType = az.stConfig.authConfig.AccountType.ADLS()
		} else {
			az.stConfig.authConfig.AccountType = az.stConfig.authConfig.AccountType.BLOCK()
		}
	} else {
		var accountType AccountType
		err := accountType.Parse(opt.AccountType)
		if err != nil {
			log.Err("ParseAndValidateConfig : Failed to parse account type %s", opt.AccountType)
			return errors.New("invalid account type")
		}

		if accountType == EAccountType.INVALID_ACC() {
			log.Err("ParseAndValidateConfig : Invalid account type %s", opt.AccountType)
			return errors.New("invalid account type")
		}

		az.stConfig.authConfig.AccountType = accountType
	}

	// Validate container name is present or not
	err := config.UnmarshalKey("mount-all-containers", &az.stConfig.mountAllContainers)
	if err != nil {
		log.Err("ParseAndValidateConfig : Failed to detect mount-all-container")
	}

	if !az.stConfig.mountAllContainers && opt.Container == "" {
		return errors.New("container name not provided")
	}

	az.stConfig.container = opt.Container

	if config.IsSet(compName + ".use-https") {
		opt.UseHTTP = !opt.UseHTTPS
	}

	if opt.CPKEnabled {
		if opt.CPKEncryptionKey == "" || opt.CPKEncryptionKeySha256 == "" {
			log.Err("ParseAndValidateConfig : CPK key or CPK key sha256 not provided")
			return errors.New("CPK key or key sha256 not provided")
		}
		az.stConfig.cpkEnabled = opt.CPKEnabled
		az.stConfig.cpkEncryptionKey = opt.CPKEncryptionKey
		az.stConfig.cpkEncryptionKeySha256 = opt.CPKEncryptionKeySha256
	}

	// Validate endpoint
	if opt.Endpoint == "" {
		log.Warn("ParseAndValidateConfig : account endpoint not provided, assuming the default .core.windows.net style endpoint")
		if az.stConfig.authConfig.AccountType == EAccountType.BLOCK() {
			opt.Endpoint = fmt.Sprintf("%s.blob.core.windows.net", opt.AccountName)
		} else if az.stConfig.authConfig.AccountType == EAccountType.ADLS() {
			opt.Endpoint = fmt.Sprintf("%s.dfs.core.windows.net", opt.AccountName)
		}
	}
	az.stConfig.authConfig.Endpoint = opt.Endpoint
	az.stConfig.authConfig.Endpoint = formatEndpointProtocol(az.stConfig.authConfig.Endpoint, opt.UseHTTP)
	az.stConfig.authConfig.Endpoint = formatEndpointAccountType(az.stConfig.authConfig.Endpoint, az.stConfig.authConfig.AccountType)

	az.stConfig.authConfig.ActiveDirectoryEndpoint = opt.ActiveDirectoryEndpoint
	az.stConfig.authConfig.ActiveDirectoryEndpoint = formatEndpointProtocol(az.stConfig.authConfig.ActiveDirectoryEndpoint, false)

	// If subdirectory is mounted, take the prefix path
	az.stConfig.prefixPath = removeLeadingSlashes(opt.PrefixPath)

	// Block list call on mount for given amount of time
	az.stConfig.cancelListForSeconds = opt.CancelListForSeconds

	az.stConfig.telemetry = opt.Telemetry

	httpProxyProvided := opt.HttpProxyAddress != ""
	httpsProxyProvided := opt.HttpsProxyAddress != ""

	// Set whether to use http or https and proxy
	if opt.UseHTTP {
		az.stConfig.authConfig.UseHTTP = true
		if httpProxyProvided {
			az.stConfig.proxyAddress = opt.HttpProxyAddress
		} else if httpsProxyProvided {
			az.stConfig.proxyAddress = opt.HttpsProxyAddress
		}
	} else {
		if httpsProxyProvided {
			az.stConfig.proxyAddress = opt.HttpsProxyAddress
		} else {
			if httpProxyProvided {
				log.Err("ParseAndValidateConfig : `http-proxy` Invalid : must set `use-http: true` in your config file")
				return errors.New("`http-proxy` Invalid : must set `use-http: true` in your config file")
			}
		}
	}
	az.stConfig.proxyAddress = formatEndpointProtocol(az.stConfig.proxyAddress, opt.UseHTTP)
	log.Info("ParseAndValidateConfig : using the following proxy address from the config file: %s", az.stConfig.proxyAddress)

	err = ParseAndReadDynamicConfig(az, opt, false)
	if err != nil {
		return err
	}

	log.Debug("ParseAndValidateConfig : Getting auth type")
	if opt.AuthMode == "" {
		// Based on other config decide the auth mode
		// for e.g. if sas token is set then mode shall be set to sas and if key is set then authmode shall be key
		opt.AuthMode = autoDetectAuthMode(opt)
		log.Debug("ParseAndValidateConfig : Auth type %s", opt.AuthMode)
	}

	var authType AuthType
	err = authType.Parse(opt.AuthMode)
	if err != nil {
		log.Err("ParseAndValidateConfig : Invalid auth type %s", opt.AuthMode)
		return errors.New("invalid auth type")
	}

	az.stConfig.authConfig.ObjectID = opt.ObjectID

	switch authType {
	case EAuthType.KEY():
		az.stConfig.authConfig.AuthMode = EAuthType.KEY()
		if opt.AccountKey == "" {
			return errors.New("storage key not provided")
		}
		az.stConfig.authConfig.AccountKey = opt.AccountKey
	case EAuthType.SAS():
		az.stConfig.authConfig.AuthMode = EAuthType.SAS()
		if opt.SaSKey == "" {
			return errors.New("SAS key not provided")
		}
		az.stConfig.authConfig.SASKey = sanitizeSASKey(opt.SaSKey)
	case EAuthType.MSI():
		az.stConfig.authConfig.AuthMode = EAuthType.MSI()
		err := validateMsiConfig(opt)
		if err != nil {
			return err
		}
		az.stConfig.authConfig.ApplicationID = opt.ApplicationID
		az.stConfig.authConfig.ResourceID = opt.ResourceID
	case EAuthType.SPN():
		az.stConfig.authConfig.AuthMode = EAuthType.SPN()
		if opt.ClientID == "" || (opt.ClientSecret == "" && opt.OAuthTokenFilePath == "" && opt.WorkloadIdentityToken == "") || opt.TenantID == "" {
			//lint:ignore ST1005 ignore
			return errors.New("Client ID, Tenant ID or Client Secret, OAuthTokenFilePath, WorkloadIdentityToken not provided")
		}
		az.stConfig.authConfig.ClientID = opt.ClientID
		az.stConfig.authConfig.ClientSecret = opt.ClientSecret
		az.stConfig.authConfig.TenantID = opt.TenantID
		az.stConfig.authConfig.OAuthTokenFilePath = opt.OAuthTokenFilePath
		az.stConfig.authConfig.WorkloadIdentityToken = opt.WorkloadIdentityToken
	case EAuthType.AZCLI():
		az.stConfig.authConfig.AuthMode = EAuthType.AZCLI()
	case EAuthType.WORKLOADIDENTITY():
		az.stConfig.authConfig.AuthMode = EAuthType.WORKLOADIDENTITY()
		if opt.ClientID == "" || opt.TenantID == "" || opt.ApplicationID == "" {
			return errors.New("Client ID, Tenant ID or Application ID not provided")
		}

		az.stConfig.authConfig.ClientID = opt.ClientID
		az.stConfig.authConfig.TenantID = opt.TenantID
		az.stConfig.authConfig.ApplicationID = opt.ApplicationID
		az.stConfig.authConfig.UserAssertion = opt.UserAssertion

	default:
		log.Err("ParseAndValidateConfig : Invalid auth mode %s", opt.AuthMode)
		return errors.New("invalid auth mode")
	}
	az.stConfig.authConfig.AuthResource = opt.AuthResourceString

	// Retry policy configuration
	// A user provided value of 0 doesn't make sense for MaxRetries, MaxTimeout, BackoffTime, or MaxRetryDelay.

	az.stConfig.maxRetries = 5     // Max number of retry to be done  (default 4) (v1 : 0)
	az.stConfig.maxTimeout = 900   // Max timeout for any single retry (default 1 min) (v1 : 60)
	az.stConfig.backoffTime = 4    // Delay before any retry (exponential increase) (default 4 sec)
	az.stConfig.maxRetryDelay = 60 // Maximum allowed delay before retry (default 120 sec) (v1 : 1.2)

	if opt.MaxRetries != 0 {
		az.stConfig.maxRetries = opt.MaxRetries
	}
	if opt.MaxTimeout != 0 {
		az.stConfig.maxTimeout = opt.MaxTimeout
	}
	if opt.BackoffTime != 0 {
		az.stConfig.backoffTime = opt.BackoffTime
	}
	if opt.MaxRetryDelay != 0 {
		az.stConfig.maxRetryDelay = opt.MaxRetryDelay
	}

	if config.IsSet(compName + ".set-content-type") {
		log.Warn("unsupported v1 CLI parameter: set-content-type is always true in blobfuse2.")
	}
	if config.IsSet(compName + ".ca-cert-file") {
		log.Warn("unsupported v1 CLI parameter: ca-cert-file is not supported in blobfuse2. Use the default ca cert path for your environment.")
	}
	if config.IsSet(compName + ".debug-libcurl") {
		log.Warn("unsupported v1 CLI parameter: debug-libcurl is not applicable in blobfuse2.")
	}

	az.stConfig.preserveACL = opt.PreserveACL
	if opt.Filter != "" {
		err = configureBlobFilter(az, opt)
		if err != nil {
			return err
		}
	}

	log.Crit("ParseAndValidateConfig : account %s, container %s, account-type %s, auth %s, prefix %s, endpoint %s, MD5 %v %v, virtual-directory %v, disable-compression %v, CPK %v",
		az.stConfig.authConfig.AccountName, az.stConfig.container, az.stConfig.authConfig.AccountType, az.stConfig.authConfig.AuthMode,
		az.stConfig.prefixPath, az.stConfig.authConfig.Endpoint, az.stConfig.validateMD5, az.stConfig.updateMD5, az.stConfig.virtualDirectory, az.stConfig.disableCompression, az.stConfig.cpkEnabled)
	log.Crit("ParseAndValidateConfig : use-HTTP %t, block-size %d, max-concurrency %d, default-tier %v, fail-unsupported-op %t, mount-all-containers %t", az.stConfig.authConfig.UseHTTP, az.stConfig.blockSize, az.stConfig.maxConcurrency, az.stConfig.defaultTier, az.stConfig.ignoreAccessModifiers, az.stConfig.mountAllContainers)
	log.Crit("ParseAndValidateConfig : Retry Config: retry-count %d, max-timeout %d, backoff-time %d, max-delay %d, preserve-acl: %v",
		az.stConfig.maxRetries, az.stConfig.maxTimeout, az.stConfig.backoffTime, az.stConfig.maxRetryDelay, az.stConfig.preserveACL)

	log.Crit("ParseAndValidateConfig : Telemetry : %s, honour-ACL %v, cap-mbps-read %d, cap-iops %d, skip-mount-validation %t",
		az.stConfig.telemetry, az.stConfig.honourACL, az.stConfig.capMbpsRead, az.stConfig.capIOps, az.stConfig.skipMountValidation)

	return nil
}

func configureBlobFilter(azStorage *AzStorage, opt AzStorageOptions) error {
	readonly := false
	_ = config.UnmarshalKey("read-only", &readonly)
	if !readonly {
		log.Err("configureBlobFilter: Blob filters are supported only in read-only mode")
		return errors.New("blobfilter is supported only in read-only mode")
	}

	azStorage.stConfig.filter = &blobfilter.BlobFilter{}
	err := azStorage.stConfig.filter.Configure(opt.Filter)
	if err != nil {
		log.Err("configureBlobFilter : Failed to configure blob filter %s", err.Error())
		return errors.New("failed to configure blob filter")
	}
	azStorage.stConfig.filterHasTag = filterReferencesTag(opt.Filter)

	log.Crit("configureBlobFilter : Blob filter configured %s", opt.Filter)
	return nil
}

// filterReferencesTag returns true when the raw filter expression includes a
// `tag=` clause. The blobfilter package does not expose its parsed filter set,
// so we inspect the input string ourselves to know whether GetAttr paths must
// fetch blob index tags before evaluating the filter.
func filterReferencesTag(filter string) bool {
	for clause := range strings.SplitSeq(filter, "||") {
		for sub := range strings.SplitSeq(clause, "&&") {
			token := strings.TrimSpace(sub)
			lowered := strings.ToLower(strings.Map(func(r rune) rune {
				if r == ' ' || r == '\t' {
					return -1
				}
				return r
			}, token))
			if strings.HasPrefix(lowered, "tag=") || strings.HasPrefix(lowered, "tag!=") {
				return true
			}
		}
	}
	return false
}

// blockSizeInBytes : Convert the block-size-mb config to bytes, after checking that a block can have that size.
func blockSizeInBytes(sizeMB int64) (int64, error) {
	const maxSizeMB = blockblob.MaxStageBlockBytes / (1024 * 1024)
	if sizeMB < 0 {
		return 0, fmt.Errorf("block size can not be negative: %d MB", sizeMB)
	}
	if sizeMB > maxSizeMB {
		return 0, fmt.Errorf("block size is too large: %d MB, a block can have at most %d MB", sizeMB, int64(maxSizeMB))
	}
	return sizeMB * 1024 * 1024, nil
}

// ParseAndReadDynamicConfig : On config change read only the required config
func ParseAndReadDynamicConfig(az *AzStorage, opt AzStorageOptions, reload bool) error {
	log.Trace("ParseAndReadDynamicConfig : Reparsing config")

	// If block size and max concurrency is configured use those
	// A user provided value of 0 doesn't make sense for BlockSize, or MaxConcurrency.
	blockSize := az.stConfig.blockSize
	if opt.BlockSize != 0 {
		var err error
		blockSize, err = blockSizeInBytes(opt.BlockSize)
		if err != nil {
			log.Err("ParseAndReadDynamicConfig : %s", err.Error())
			return err
		}
	}

	if reload {
		if err := reloadAuth(az, opt); err != nil {
			return err
		}
	}

	az.stConfig.blockSize = blockSize

	if opt.MaxConcurrency != 0 {
		az.stConfig.maxConcurrency = opt.MaxConcurrency
	}

	// Populate default tier
	if opt.DefaultTier != "" {
		az.stConfig.defaultTier = getAccessTierType(opt.DefaultTier)
	}

	az.stConfig.ignoreAccessModifiers = !opt.FailUnsupportedOp
	az.stConfig.validateMD5 = opt.ValidateMD5
	az.stConfig.updateMD5 = opt.UpdateMD5

	if config.IsSet(compName + ".virtual-directory") {
		az.stConfig.virtualDirectory = opt.VirtualDirectory
	} else {
		az.stConfig.virtualDirectory = true
	}

	if config.IsSet(compName+".max-results-for-list") && opt.MaxResultsForList > 0 {
		az.stConfig.maxResultsForList = opt.MaxResultsForList
	} else {
		az.stConfig.maxResultsForList = DefaultMaxResultsForList
	}

	az.stConfig.disableCompression = true
	if config.IsSet(compName+".disable-compression") && !opt.DisableCompression {
		log.Warn("AzStorage::ParseAndReadDynamicConfig : 'disable-compression: false' is deprecated and ignored; transport-layer decompression is always disabled to preserve byte-range integrity.")
	}

	if config.IsSet(compName + ".honour-acl") {
		az.stConfig.honourACL = opt.HonourACL
	} else {
		az.stConfig.honourACL = false
	}

	// Rate limiting, default is no limit
	az.stConfig.capMbpsRead = -1
	az.stConfig.capIOps = -1

	if opt.CapMbpsRead > 0 {
		az.stConfig.capMbpsRead = opt.CapMbpsRead
	}

	if opt.CapIOps > 0 {
		az.stConfig.capIOps = opt.CapIOps
	}

	return nil
}

func reloadAuth(az *AzStorage, opt AzStorageOptions) error {
	mode := opt.AuthMode
	if mode == "" {
		mode = autoDetectAuthMode(opt)
	}
	var authType AuthType
	if err := authType.Parse(mode); err != nil {
		return errors.New("invalid auth type")
	}
	if authType != az.stConfig.authConfig.AuthMode {
		return errors.New("changing authentication mode requires a remount")
	}
	if authType != EAuthType.SAS() {
		return nil
	}
	if opt.SaSKey == "" {
		return errors.New("SAS key not provided")
	}
	oldSAS := az.stConfig.authConfig.SASKey
	newSAS := sanitizeSASKey(opt.SaSKey)
	if newSAS == oldSAS {
		return nil
	}
	if err := az.storage.UpdateServiceClient("saskey", newSAS); err != nil {
		if rollbackErr := az.storage.UpdateServiceClient("saskey", oldSAS); rollbackErr != nil {
			log.Err("AzStorage::reloadAuth : Failed to restore the previous SAS client")
		}
		return errors.New("SAS key update failure")
	}
	az.stConfig.authConfig.SASKey = newSAS
	log.Info("AzStorage::reloadAuth : SAS key updated")
	return nil
}
