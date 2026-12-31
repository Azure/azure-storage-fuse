// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/config"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"gopkg.in/yaml.v3"
)

type configTestSuite struct {
	suite.Suite
}

func (s *configTestSuite) SetupTest() {
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic("Unable to set silent logger as default.")
	}
}

func (s *configTestSuite) TestEmptyAccountName() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Contains(err.Error(), "account name not provided")

}

func (s *configTestSuite) TestEmptyAccountType() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
}

func (s *configTestSuite) TestInvalidAccountType() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.AccountType = "abcd"

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Contains(err.Error(), "invalid account type")

	opt.AccountType = "INVALID_ACC"
	err = ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Contains(err.Error(), "invalid account type")
}

func (s *configTestSuite) TestUseADLSFlag() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.AccountType = "abcd"

	config.SetBool(compName+".use-adls", true)
	opt.UseAdls = true
	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AccountType, az.stConfig.authConfig.AccountType.ADLS())

	config.SetBool(compName+".use-adls", true)
	opt.UseAdls = false
	err = ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AccountType, az.stConfig.authConfig.AccountType.BLOCK())
}

func (s *configTestSuite) TestBlockSize() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"
	opt.SaSKey = "sv=test"
	opt.BlockSize = 10

	err := ParseAndValidateConfig(az, opt)
	s.Require().NoError(err)
	assert.Equal(opt.BlockSize*1024*1024, az.stConfig.blockSize)

	// block-size-mb is in MiB, and a block can have at most 4000 MiB
	opt.BlockSize = 4000
	err = ParseAndValidateConfig(az, opt)
	s.Require().NoError(err)
	assert.Equal(int64(blockblob.MaxStageBlockBytes), az.stConfig.blockSize)

	opt.BlockSize = 4001
	err = ParseAndValidateConfig(az, opt)
	assert.ErrorContains(err, "block size is too large")

	opt.BlockSize = -1
	err = ParseAndValidateConfig(az, opt)
	assert.ErrorContains(err, "block size can not be negative")

	// A config reload validates the block size as well
	err = ParseAndReadDynamicConfig(az, AzStorageOptions{BlockSize: 4001}, true)
	assert.ErrorContains(err, "block size is too large")
}

func TestUpdateConfigRefreshesDownloadOptions(t *testing.T) {
	bb := &BlockBlob{}
	require.NoError(t, bb.Configure(AzStorageConfig{
		blockSize: 1, maxConcurrency: 2, cpkEnabled: true,
		cpkEncryptionKey: "test-key", cpkEncryptionKeySha256: "test-key-hash",
	}))
	options := bb.downloadOptions.Load()

	require.NoError(t, bb.UpdateConfig(AzStorageConfig{blockSize: 3, maxConcurrency: 4}))
	updated := bb.downloadOptions.Load()
	assert.EqualValues(t, 3, updated.BlockSize)
	assert.EqualValues(t, 4, updated.Concurrency)
	require.NotNil(t, updated.CPKInfo)
	require.NotNil(t, updated.CPKInfo.EncryptionKey)
	require.NotNil(t, updated.CPKInfo.EncryptionKeySHA256)
	assert.Equal(t, "test-key", *updated.CPKInfo.EncryptionKey)
	assert.Equal(t, "test-key-hash", *updated.CPKInfo.EncryptionKeySHA256)
	// Downloads in flight keep the options that they copied
	assert.EqualValues(t, 1, options.BlockSize)
}

func (s *configTestSuite) TestUserAssertionYAMLRoundTrip() {
	defer config.ResetConfig()
	data, err := yaml.Marshal(map[string]AzStorageOptions{compName: {UserAssertion: "test-assertion"}})
	s.Require().NoError(err)
	s.Require().NoError(config.ReadConfigFromReader(strings.NewReader(string(data))))

	var opt AzStorageOptions
	s.Require().NoError(config.UnmarshalKey(compName, &opt))
	s.Equal("test-assertion", opt.UserAssertion)
}

func (s *configTestSuite) TestProtoType() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"

	config.SetBool(compName+".use-https", true)
	opt.UseHTTPS = true
	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.False(az.stConfig.authConfig.UseHTTP)

	config.SetBool(compName+".use-https", false)
	opt.UseHTTPS = false
	opt.AccountType = "adls"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.True(az.stConfig.authConfig.UseHTTP)
}

func (s *configTestSuite) TestProxyConfig() {
	defer config.ResetConfig()
	assert := assert.New(s.T())

	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"

	config.SetBool(compName+".use-https", false)
	opt.UseHTTPS = false

	opt.HttpsProxyAddress = "127.0.0.1"
	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.proxyAddress, formatEndpointProtocol(opt.HttpsProxyAddress, !opt.UseHTTPS))

	opt.HttpsProxyAddress = "https://128.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.proxyAddress, formatEndpointProtocol(opt.HttpsProxyAddress, !opt.UseHTTPS))

	opt.HttpsProxyAddress = "http://129.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.proxyAddress, formatEndpointProtocol(opt.HttpsProxyAddress, !opt.UseHTTPS))

	opt.HttpProxyAddress = "130.0.0.1"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.proxyAddress, formatEndpointProtocol(opt.HttpProxyAddress, !opt.UseHTTPS))

	opt.HttpProxyAddress = "http://131.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.proxyAddress, formatEndpointProtocol(opt.HttpProxyAddress, !opt.UseHTTPS))

	config.SetBool(compName+".use-https", true)
	opt.UseHTTPS = true
	opt.HttpsProxyAddress = ""

	opt.HttpProxyAddress = "132.0.0.1"
	err = ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Contains(err.Error(), "`http-proxy` Invalid : must set `use-http: true`")

	opt.HttpsProxyAddress = "133.0.0.1"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.proxyAddress, formatEndpointProtocol(opt.HttpsProxyAddress, !opt.UseHTTPS))

	opt.HttpsProxyAddress = "http://134.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.proxyAddress, formatEndpointProtocol(opt.HttpsProxyAddress, !opt.UseHTTPS))

	opt.HttpsProxyAddress = "https://135.0.0.1:8080/"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.proxyAddress, formatEndpointProtocol(opt.HttpsProxyAddress, !opt.UseHTTPS))
}

func (s *configTestSuite) TestMaxResultsForList() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"

	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(DefaultMaxResultsForList, az.stConfig.maxResultsForList)

	config.Set(compName+".max-results-for-list", "10")
	opt.MaxResultsForList = 10
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.maxResultsForList, opt.MaxResultsForList)
}

func (s *configTestSuite) TestAuthModeNotSet() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"

	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.MSI())
}

func (s *configTestSuite) TestAuthModeKey() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"
	opt.AuthMode = "key"

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.KEY())
	assert.Contains(err.Error(), "storage key not provided")

	opt.AccountKey = "abc"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.AccountKey, opt.AccountKey)
}

func (s *configTestSuite) TestAuthModeSAS() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"
	opt.AuthMode = "sas"

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.SAS())
	assert.Contains(err.Error(), "SAS key not provided")

	opt.SaSKey = "abc"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
}

func (s *configTestSuite) TestAuthModeMSI() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"
	opt.AuthMode = "msi"

	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.MSI())

	opt.ApplicationID = "abc"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.MSI())
	assert.Equal(az.stConfig.authConfig.ApplicationID, opt.ApplicationID)
	assert.Empty(az.stConfig.authConfig.ResourceID)

	// test more than one credential passed for msi
	opt.ResourceID = "123"
	err = validateMsiConfig(opt)
	assert.Error(err)
	opt.ApplicationID = ""

	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.ResourceID, opt.ResourceID)

	opt.ResourceID = ""
	opt.ObjectID = "1234obj"

	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.ObjectID, opt.ObjectID)
}

func (s *configTestSuite) TestAuthModeSPN() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"
	opt.AuthMode = "spn"

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.SPN())
	assert.Contains(err.Error(), "Client ID, Tenant ID or Client Secret, OAuthTokenFilePath, WorkloadIdentityToken not provided")

	opt.ClientID = "abc"
	err = ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal(az.stConfig.authConfig.AuthMode, EAuthType.SPN())
	assert.Contains(err.Error(), "Client ID, Tenant ID or Client Secret, OAuthTokenFilePath, WorkloadIdentityToken not provided")

	opt.ClientSecret = "123"
	opt.TenantID = "xyz"
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.Equal(az.stConfig.authConfig.ClientID, opt.ClientID)
	assert.Equal(az.stConfig.authConfig.ClientSecret, opt.ClientSecret)
	assert.Equal(az.stConfig.authConfig.TenantID, opt.TenantID)
}

func (s *configTestSuite) TestOtherFlags() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"
	opt.AuthMode = "sas"

	// opt.SaSKey = "xyz"
	opt.MaxRetries = 10
	opt.MaxTimeout = 10
	opt.BackoffTime = 10
	opt.MaxRetryDelay = 10
	opt.BlockSize = 5
	opt.MaxConcurrency = 20
	opt.DefaultTier = "hot"

	config.SetBool(compName+".set-content-type", true)
	config.SetBool(compName+".ca-cert-file", true)
	config.SetBool(compName+".debug-libcurl", true)

	err := ParseAndValidateConfig(az, opt)
	assert.Error(err)
	assert.Equal("SAS key not provided", err.Error())
}

func (s *configTestSuite) TestCompressionType() {
	for _, tc := range []struct {
		name       string
		yamlExtra  string
		cliArgs    []string
		expectWarn bool
	}{
		{
			name:       "default omitted",
			yamlExtra:  "",
			expectWarn: false,
		},
		{
			name:       "explicit yaml true",
			yamlExtra:  "  disable-compression: true\n",
			expectWarn: false,
		},
		{
			name:       "explicit yaml false is ignored with warning",
			yamlExtra:  "  disable-compression: false\n",
			expectWarn: true,
		},
		{
			name:       "explicit cli true",
			cliArgs:    []string{"--disable-compression=true"},
			expectWarn: false,
		},
		{
			name:       "explicit cli false is ignored with warning",
			cliArgs:    []string{"--disable-compression=false"},
			expectWarn: true,
		},
	} {
		s.Run(tc.name, func() {
			config.ResetConfig()
			defer config.ResetConfig()
			t := s.T()

			disableCompression := config.AddBoolFlag("disable-compression", true, "Disable transport layer compression (deprecated: always enabled; false is ignored).")
			config.BindPFlag(compName+".disable-compression", disableCompression)
			if len(tc.cliArgs) > 0 {
				fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
				config.AttachToFlagSet(fs)
				require.NoError(t, fs.Parse(tc.cliArgs))
			}

			logPath := filepath.Join(t.TempDir(), "blobfuse2.log")
			require.NoError(t, log.SetDefaultLogger("base", common.LogConfig{
				FilePath: logPath,
				Level:    common.ELogLevel.LOG_WARNING(),
			}))
			t.Cleanup(func() {
				_ = log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
			})

			cfg := "azstorage:\n  account-name: abcd\n  container: abcd\n  mode: key\n  account-key: dGVzdGtleQ==\n" + tc.yamlExtra
			require.NoError(t, config.ReadConfigFromReader(strings.NewReader(cfg)))

			var opt AzStorageOptions
			require.NoError(t, config.UnmarshalKey(compName, &opt))

			az := &AzStorage{}
			require.NoError(t, ParseAndValidateConfig(az, opt))
			assert.True(t, az.stConfig.disableCompression)

			require.NoError(t, log.Destroy())
			logBytes, err := os.ReadFile(logPath)
			require.NoError(t, err)
			if tc.expectWarn {
				assert.Contains(t, string(logBytes), "'disable-compression: false' is deprecated and ignored")
			} else {
				assert.NotContains(t, string(logBytes), "'disable-compression: false' is deprecated and ignored")
			}
		})
	}
}

func (s *configTestSuite) TestSASRefresh() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"
	opt.AuthMode = "sas"

	opt.SaSKey = "xyz"
	opt.MaxRetries = 10
	opt.MaxTimeout = 10
	opt.BackoffTime = 10
	opt.MaxRetryDelay = 10
	opt.BlockSize = 5
	opt.MaxConcurrency = 20
	opt.DefaultTier = "hot"

	config.SetBool(compName+".set-content-type", true)
	config.SetBool(compName+".ca-cert-file", true)
	config.SetBool(compName+".debug-libcurl", true)

	az.stConfig.authConfig.AuthMode = EAuthType.SAS()
	az.storage = &BlockBlob{Auth: &azAuthBlobSAS{azAuthSAS: azAuthSAS{azAuthBase: azAuthBase{config: azAuthConfig{Endpoint: "abcd:://qreq!@#$%^&*()_)(*&^%$#"}}}}}
	err := ParseAndReadDynamicConfig(az, opt, true)
	assert.NoError(err)
}

func (s *configTestSuite) TestRateLimitConfig() {
	defer config.ResetConfig()
	assert := assert.New(s.T())
	az := &AzStorage{}
	opt := AzStorageOptions{}
	opt.AccountName = "abcd"
	opt.Container = "abcd"
	opt.AuthMode = "key"
	opt.AccountKey = "abcd"

	// Test default values (no limit)
	err := ParseAndReadDynamicConfig(az, opt, false)
	assert.NoError(err)
	assert.Equal(int64(-1), az.stConfig.capMbpsRead)
	assert.Equal(int64(-1), az.stConfig.capIOps)

	// Test setting limits
	opt.CapMbpsRead = 100
	opt.CapIOps = 10
	err = ParseAndReadDynamicConfig(az, opt, false)
	assert.NoError(err)
	assert.Equal(int64(100), az.stConfig.capMbpsRead)
	assert.Equal(int64(10), az.stConfig.capIOps)

	// Test setting only one limit
	opt.CapMbpsRead = 200
	opt.CapIOps = 0 // reset to no limit

	err = ParseAndReadDynamicConfig(az, opt, false)
	assert.NoError(err)
	assert.Equal(int64(200), az.stConfig.capMbpsRead)
	assert.Equal(int64(-1), az.stConfig.capIOps)
}

func (s *configTestSuite) TestSkipMountValidationConfig() {
	defer config.ResetConfig()
	assert := assert.New(s.T())

	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName: "abcd",
		Container:   "abcd",
		AccountType: "block",
	}
	err := ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.False(az.stConfig.skipMountValidation)

	opt.SkipMountValidation = false
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.False(az.stConfig.skipMountValidation)

	opt.SkipMountValidation = true
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.True(az.stConfig.skipMountValidation)
	// Account type and auth selection are unchanged by the skip flag.
	assert.Equal(EAccountType.BLOCK(), az.stConfig.authConfig.AccountType)
	assert.Equal(EAuthType.MSI(), az.stConfig.authConfig.AuthMode)
}

func (s *configTestSuite) TestSkipMountValidationRequiresAccountType() {
	defer config.ResetConfig()
	assert := assert.New(s.T())

	az := &AzStorage{}
	opt := AzStorageOptions{
		AccountName:         "abcd",
		Container:           "abcd",
		SkipMountValidation: true,
	}

	err := ParseAndValidateConfig(az, opt)
	assert.EqualError(err, "account type must be explicitly provided when skip-mount-validation is enabled")
}

func (s *configTestSuite) TestSkipMountValidationYaml() {
	defer config.ResetConfig()
	assert := assert.New(s.T())

	cfg := `
azstorage:
  account-name: abcd
  container: cnt
  type: adls
  mode: sas
  sas: "?sv=2020-08-04&sig=not-a-secret"
  skip-mount-validation: true
`
	err := config.ReadConfigFromReader(strings.NewReader(cfg))
	assert.NoError(err)

	opt := AzStorageOptions{}
	err = config.UnmarshalKey(compName, &opt)
	assert.NoError(err)
	assert.True(opt.SkipMountValidation)

	az := &AzStorage{}
	err = ParseAndValidateConfig(az, opt)
	assert.NoError(err)
	assert.True(az.stConfig.skipMountValidation)
	assert.Equal(EAccountType.ADLS(), az.stConfig.authConfig.AccountType)
	assert.Equal(EAuthType.SAS(), az.stConfig.authConfig.AuthMode)
	assert.NotContains(az.stConfig.authConfig.SASKey, "account-key")
}

func TestConfigTestSuite(t *testing.T) {
	suite.Run(t, new(configTestSuite))
}

// fakeServiceClientConn records the options that UpdateServiceClient gets.
type fakeServiceClientConn struct {
	AzConnection
	updates   []string
	rejectSAS string
}

func (f *fakeServiceClientConn) UpdateServiceClient(key, value string) error {
	f.updates = append(f.updates, key+"="+value)
	if value == f.rejectSAS {
		return errors.New("test client rejected SAS")
	}
	return nil
}

func (s *configTestSuite) TestReloadSASWithoutAuthMode() {
	defer config.ResetConfig()
	conn := &fakeServiceClientConn{}
	az := &AzStorage{storage: conn}
	az.stConfig.authConfig.AuthMode = EAuthType.SAS()
	az.stConfig.authConfig.SASKey = "?sv=old"

	// The auth mode of a config with only a SAS is SAS, so a reload updates the SAS
	err := ParseAndReadDynamicConfig(az, AzStorageOptions{SaSKey: "sv=new"}, true)
	s.Require().NoError(err)
	s.Equal([]string{"saskey=?sv=new"}, conn.updates)
	s.Equal(EAuthType.SAS(), az.stConfig.authConfig.AuthMode)
	s.Equal("?sv=new", az.stConfig.authConfig.SASKey)

	s.Require().NoError(ParseAndReadDynamicConfig(az, AzStorageOptions{SaSKey: "?sv=new"}, true))
	s.Len(conn.updates, 1)
}

func (s *configTestSuite) TestReloadRejectsAuthModeChanges() {
	for _, tc := range []struct {
		name string
		mode AuthType
		sas  string
		opt  AzStorageOptions
	}{
		{"key to explicit SAS", EAuthType.KEY(), "", AzStorageOptions{AuthMode: "sas", SaSKey: "sv=new"}},
		{"key to inferred SAS", EAuthType.KEY(), "", AzStorageOptions{SaSKey: "sv=new"}},
		{"SAS to explicit key", EAuthType.SAS(), "?sv=old", AzStorageOptions{AuthMode: "key", AccountKey: "test-key"}},
		{"SAS to inferred key", EAuthType.SAS(), "?sv=old", AzStorageOptions{AccountKey: "test-key"}},
		{"key to MSI", EAuthType.KEY(), "", AzStorageOptions{AuthMode: "msi"}},
	} {
		s.Run(tc.name, func() {
			conn := &fakeServiceClientConn{}
			az := &AzStorage{storage: conn}
			az.stConfig.authConfig.AuthMode = tc.mode
			az.stConfig.authConfig.SASKey = tc.sas

			err := ParseAndReadDynamicConfig(az, tc.opt, true)
			s.Require().ErrorContains(err, "requires a remount")
			s.Equal(tc.mode, az.stConfig.authConfig.AuthMode)
			s.Equal(tc.sas, az.stConfig.authConfig.SASKey)
			s.Empty(conn.updates)
		})
	}
}

func (s *configTestSuite) TestFailedSASReloadDoesNotApplySettings() {
	conn := &fakeServiceClientConn{rejectSAS: "?sv=bad"}
	az := &AzStorage{storage: conn}
	az.stConfig.authConfig.AuthMode = EAuthType.SAS()
	az.stConfig.authConfig.SASKey = "?sv=old"
	az.stConfig.blockSize = 16 * 1024 * 1024
	az.stConfig.maxConcurrency = 4

	err := ParseAndReadDynamicConfig(az, AzStorageOptions{SaSKey: "sv=bad", BlockSize: 64, MaxConcurrency: 8}, true)
	s.Require().ErrorContains(err, "SAS key update failure")
	s.Equal([]string{"saskey=?sv=bad", "saskey=?sv=old"}, conn.updates)
	s.Equal("?sv=old", az.stConfig.authConfig.SASKey)

	s.Require().NoError(ParseAndReadDynamicConfig(az, AzStorageOptions{SaSKey: "sv=new"}, true))
	s.Equal("?sv=new", az.stConfig.authConfig.SASKey)
	s.EqualValues(16*1024*1024, az.stConfig.blockSize)
	s.EqualValues(4, az.stConfig.maxConcurrency)
}

func (s *configTestSuite) TestInvalidBlockSizeDoesNotRotateSAS() {
	conn := &fakeServiceClientConn{}
	az := &AzStorage{storage: conn}
	az.stConfig.authConfig.AuthMode = EAuthType.SAS()
	az.stConfig.authConfig.SASKey = "?sv=old"

	err := ParseAndReadDynamicConfig(az, AzStorageOptions{SaSKey: "sv=new", BlockSize: 4001}, true)
	s.Require().ErrorContains(err, "block size is too large")
	s.Empty(conn.updates)
	s.Equal("?sv=old", az.stConfig.authConfig.SASKey)
}
