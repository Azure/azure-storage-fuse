// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"context"
	"maps"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scopeRecorder is a credential that records the scopes that it gets a token for.
type scopeRecorder struct {
	scopes []string
}

func (r *scopeRecorder) GetToken(_ context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	r.scopes = options.Scopes
	return azcore.AccessToken{Token: "token"}, nil
}

func TestWithAuthResourceSetsTokenScope(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	for _, tt := range []struct {
		resource string
		scope    string
	}{
		// Without auth-resource the token is for the scope that the storage client asks for
		{resource: "", scope: "https://storage.azure.com/.default"},
		{resource: "https://account.blob.core.windows.net/", scope: "https://account.blob.core.windows.net/.default"},
		{resource: "https://storage.azure.com", scope: "https://storage.azure.com/.default"},
		{resource: "api://custom/.default", scope: "api://custom/.default"},
	} {
		t.Run(tt.resource, func(t *testing.T) {
			recorder := &scopeRecorder{}
			cred := withAuthResource(recorder, tt.resource)

			_, err := cred.GetToken(context.Background(), policy.TokenRequestOptions{Scopes: []string{"https://storage.azure.com/.default"}})
			require.NoError(t, err)
			assert.Equal(t, []string{tt.scope}, recorder.scopes)
		})
	}
}

func TestOAuthCredentialsUseAuthResource(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	config := azAuthConfig{
		Endpoint:     "https://account.blob.core.windows.net/",
		AuthResource: "https://account.blob.core.windows.net/",
		TenantID:     "00000000-0000-0000-0000-000000000000",
		ClientID:     "00000000-0000-0000-0000-000000000000",
		ClientSecret: "secret",
	}

	msi, err := (&azAuthMSI{azAuthBase: azAuthBase{config: config}}).getTokenCredential()
	require.NoError(t, err)

	spn, err := (&azAuthSPN{azAuthBase: azAuthBase{config: config}}).getTokenCredential()
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		cred azcore.TokenCredential
	}{{"MSI", msi}, {"SPN", spn}} {
		t.Run(tc.name, func(t *testing.T) {
			cred, ok := tc.cred.(*scopedTokenCredential)
			require.True(t, ok, "credential did not override the storage client's scope")
			recorder := &scopeRecorder{}
			cred.TokenCredential = recorder
			_, err := cred.GetToken(t.Context(), policy.TokenRequestOptions{Scopes: []string{"https://storage.azure.com/.default"}})
			require.NoError(t, err)
			assert.Equal(t, []string{"https://account.blob.core.windows.net/.default"}, recorder.scopes)
		})
	}
}

func TestSPNAssertionCredentialValidatesConfiguredAuthority(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	spn := &azAuthSPN{azAuthBase: azAuthBase{config: azAuthConfig{
		Endpoint:                "https://account.blob.core.windows.net/",
		ActiveDirectoryEndpoint: "https://authority.example",
		TenantID:                "00000000-0000-0000-0000-000000000000",
		ClientID:                "00000000-0000-0000-0000-000000000000",
		WorkloadIdentityToken:   "test-assertion",
	}}}

	_, err := spn.getTokenCredential()
	require.NoError(t, err)
	// If aadendpoint is ignored, the SDK uses its default HTTPS authority and accepts this too.
	spn.config.ActiveDirectoryEndpoint = "http://authority.example"
	_, err = spn.getTokenCredential()
	require.Error(t, err)
}

// The cloud configuration of the credentials is a copy of a global one of the SDK, which auth-resource must not change.
func TestAzIdentityClientOptionsKeepGlobalCloudConfiguration(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	// Some SDK packages register the Resource Manager service of the cloud when they are linked in
	services := cloud.AzurePublic.Services
	saved := maps.Clone(services)
	services[cloud.ResourceManager] = cloud.ServiceConfiguration{Audience: "https://management.core.windows.net/", Endpoint: "https://management.azure.com"}
	t.Cleanup(func() {
		maps.DeleteFunc(services, func(cloud.ServiceName, cloud.ServiceConfiguration) bool { return true })
		maps.Copy(services, saved)
	})
	expected := maps.Clone(services)

	_ = (&azOAuthBase{}).getAzIdentityClientOptions(&azAuthConfig{
		Endpoint:     "https://account.blob.core.windows.net/",
		AuthResource: "https://account.blob.core.windows.net/",
	})
	assert.Equal(t, expected, cloud.AzurePublic.Services)
}
