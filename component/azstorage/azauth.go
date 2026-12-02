// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"context"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
)

// AzAuthConfig : Config to authenticate to storage
type azAuthConfig struct {
	// Account
	AccountName string
	UseHTTP     bool
	AccountType AccountType
	AuthMode    AuthType

	// Key config
	AccountKey string

	// SAS config
	SASKey string

	// MSI config
	ApplicationID string
	ResourceID    string
	ObjectID      string

	// SPN config
	TenantID                string
	ClientID                string
	ClientSecret            string
	OAuthTokenFilePath      string
	WorkloadIdentityToken   string
	ActiveDirectoryEndpoint string

	// Client assertions config
	// This will need ApplicationID, TenantID and ClientID as well
	UserAssertion string

	// Auth resource / security scope for OAuth
	AuthResource string

	Endpoint string
}

// azAuth : Interface to define a generic authentication type
type azAuth interface {
	getEndpoint() string
	setOption(key, value string)
	getServiceClient(stConfig *AzStorageConfig) (any, error)
}

// getAzAuth returns a new AzAuth
// config: Defines the AzAuthConfig
func getAzAuth(config azAuthConfig) azAuth {
	log.Debug("azAuth::getAzAuth : Account: %s, AccountType: %s, Protocol: %s, Endpoint: %s",
		config.AccountName,
		config.AccountType,
		func(useHttp bool) string {
			if useHttp {
				return "http"
			}
			return "https"
		}(config.UseHTTP),
		config.Endpoint)

	if EAccountType.BLOCK() == config.AccountType {
		return getAzBlobAuth(config)
	} else if EAccountType.ADLS() == config.AccountType {
		return getAzDatalakeAuth(config)
	}
	return nil
}

func getAzBlobAuth(config azAuthConfig) azAuth {
	base := azAuthBase{config: config}
	if config.AuthMode == EAuthType.KEY() {
		return &azAuthBlobKey{
			azAuthKey{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.SAS() {
		return &azAuthBlobSAS{
			azAuthSAS{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.MSI() {
		return &azAuthBlobMSI{
			azAuthMSI{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.SPN() {
		return &azAuthBlobSPN{
			azAuthSPN{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.AZCLI() {
		return &azAuthBlobCLI{
			azAuthCLI{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.WORKLOADIDENTITY() {
		return &azAuthBlobWorkloadIdentity{
			azAuthWorkloadIdentity{
				azAuthBase: base,
			},
		}
	} else {
		log.Crit("azAuth::getAzBlobAuth : Auth type %s not supported. Failed to create Auth object", config.AuthMode)
	}
	return nil
}

func getAzDatalakeAuth(config azAuthConfig) azAuth {
	base := azAuthBase{config: config}
	if config.AuthMode == EAuthType.KEY() {
		return &azAuthDatalakeKey{
			azAuthKey{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.SAS() {
		return &azAuthDatalakeSAS{
			azAuthSAS{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.MSI() {
		return &azAuthDatalakeMSI{
			azAuthMSI{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.SPN() {
		return &azAuthDatalakeSPN{
			azAuthSPN{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.AZCLI() {
		return &azAuthDatalakeCLI{
			azAuthCLI{
				azAuthBase: base,
			},
		}
	} else if config.AuthMode == EAuthType.WORKLOADIDENTITY() {
		return &azAuthDatalakeWorkloadIdentity{
			azAuthWorkloadIdentity{
				azAuthBase: base,
			},
		}
	} else {
		log.Crit("azAuth::getAzDatalakeAuth : Auth type %s not supported. Failed to create Auth object", config.AuthMode)
	}
	return nil
}

type azAuthBase struct {
	config azAuthConfig
}

// SetOption : Sets any optional information for the auth.
func (base *azAuthBase) setOption(_, _ string) {}

// GetEndpoint : Gets the endpoint
func (base *azAuthBase) getEndpoint() string {
	return base.config.Endpoint
}

// this type is included in OAuth modes - spn and msi
type azOAuthBase struct{}

// getAzIdentityClientOptions : Client options of the credentials of the OAuth modes. The cloud configuration is a copy
// of a global one of the SDK, which must not be modified.
func (base *azOAuthBase) getAzIdentityClientOptions(config *azAuthConfig) azcore.ClientOptions {
	if config == nil {
		log.Err("azAuth::getAzIdentityClientOptions : azAuthConfig is nil")
		return azcore.ClientOptions{}
	}
	opts := azcore.ClientOptions{
		Cloud:   getCloudConfiguration(config.Endpoint),
		Logging: getSDKLogOptions(),
	}

	if config.ActiveDirectoryEndpoint != "" {
		log.Debug("azAuthBase::getAzIdentityClientOptions : ActiveDirectoryAuthorityHost = %s", config.ActiveDirectoryEndpoint)
		opts.Cloud.ActiveDirectoryAuthorityHost = config.ActiveDirectoryEndpoint
	}

	return opts
}

// scopedTokenCredential gets tokens for a fixed scope instead of the scope that the storage client asks for.
type scopedTokenCredential struct {
	azcore.TokenCredential
	scope string
}

func (c *scopedTokenCredential) GetToken(ctx context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	options.Scopes = []string{c.scope}
	return c.TokenCredential.GetToken(ctx, options)
}

// withAuthResource : Make cred get its tokens for the resource that auth-resource configures, if it is set. The resource
// can be given as a resource, like https://storage.azure.com/, or as a scope, like https://storage.azure.com/.default.
func withAuthResource(cred azcore.TokenCredential, authResource string) azcore.TokenCredential {
	if authResource == "" {
		return cred
	}

	scope := authResource
	if !strings.HasSuffix(scope, "/.default") {
		scope = strings.TrimRight(scope, "/") + "/.default"
	}
	log.Info("azAuth::withAuthResource : Getting tokens for scope %s", scope)
	return &scopedTokenCredential{TokenCredential: cred, scope: scope}
}
