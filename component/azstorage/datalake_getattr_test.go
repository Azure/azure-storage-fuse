// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/filesystem"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDatalakeReloadRotatesSASForBothClients(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{}))

	requests := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- r.URL.Query().Get("sig"):
		default:
			t.Error("unexpected extra storage request")
		}
		w.Header().Set("x-ms-permissions", "rw-r-----")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	cfg := AzStorageConfig{
		container: "container",
		authConfig: azAuthConfig{
			AccountType: EAccountType.ADLS(),
			AuthMode:    EAuthType.SAS(),
			Endpoint:    strings.Replace(server.URL, "127.0.0.1", "localhost", 1),
			SASKey:      "?sig=old",
		},
	}
	dl := &Datalake{}
	require.NoError(t, dl.Configure(cfg))
	require.NoError(t, dl.SetupPipeline())
	az := &AzStorage{storage: dl, stConfig: cfg}

	checkToken := func(want string) {
		t.Helper()
		for _, getAttr := range []func(string) (*internal.ObjAttr, error){dl.GetAttr, dl.BlockBlob.GetAttr} {
			_, err := getAttr("path")
			require.NoError(t, err)
			select {
			case got := <-requests:
				assert.Equal(t, want, got)
			default:
				t.Fatal("storage request not received")
			}
		}
	}
	checkToken("old")
	require.NoError(t, ParseAndReadDynamicConfig(az, AzStorageOptions{SaSKey: "sig=new"}, true))
	checkToken("new")
}

func TestDatalakeGetAttrPathProperties(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	for _, tt := range []struct {
		name        string
		permissions string // x-ms-permissions header, not sent if empty
		mode        uint32
	}{
		// An account without a hierarchical namespace returns no permissions
		{name: "no permissions"},
		// The resource type is not returned, so the path is a file
		{name: "file", permissions: "rw-r-----", mode: 0640},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodHead, r.Method)
				if tt.permissions != "" {
					w.Header().Set("x-ms-permissions", tt.permissions)
				}
				w.Header().Set("Content-Length", "0")
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			client, err := filesystem.NewClientWithNoCredential(strings.Replace(server.URL, "127.0.0.1", "localhost", 1)+"/container", nil)
			require.NoError(t, err)
			dl := &Datalake{Filesystem: client}

			attr, err := dl.GetAttr("path")
			if tt.permissions == "" {
				require.Error(t, err)
				assert.Nil(t, attr)
				return
			}
			require.NoError(t, err)
			assert.False(t, attr.IsDir())
			assert.EqualValues(t, tt.mode, attr.Mode)
		})
	}
}
