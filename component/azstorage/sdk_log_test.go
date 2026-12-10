// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azlog "github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/filesystem"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With SAS authentication, the source of a blob copy and of a path rename carries the SAS of the source. The SDK logs
// the requests at debug level with the headers that the mount allows, which must not reveal it.
func TestSDKLogDoesNotRevealSASOfRenameSource(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	var mu sync.Mutex
	var logged strings.Builder
	azlog.SetListener(func(_ azlog.Event, msg string) {
		mu.Lock()
		defer mu.Unlock()
		logged.WriteString(msg)
	})
	t.Cleanup(func() { azlog.SetListener(nil) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"0x8D1"`)
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
		switch {
		case r.Header.Get("x-ms-copy-source") != "":
			w.Header().Set("x-ms-copy-status", "success")
			w.WriteHeader(http.StatusAccepted)
		case r.Header.Get("x-ms-rename-source") != "":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/src"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead:
			w.Header().Set("x-ms-error-code", "BlobNotFound")
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	const sas = "sv=2022-11-02&sig=SECRETSIGNATURE"
	options := azcore.ClientOptions{
		Logging: policy.LogOptions{AllowedHeaders: allowedHeaders, AllowedQueryParams: allowedQueryParams},
		Retry:   policy.RetryOptions{MaxRetries: -1},
	}

	blobClient, err := container.NewClientWithNoCredential(server.URL+"/account/container?"+sas, &container.ClientOptions{ClientOptions: options})
	require.NoError(t, err)
	require.NoError(t, (&BlockBlob{Container: blobClient}).RenameFile("src", "dst", nil))

	fsClient, err := filesystem.NewClientWithNoCredential(strings.Replace(server.URL, "127.0.0.1", "localhost", 1)+"/container?"+sas,
		&filesystem.ClientOptions{ClientOptions: options})
	require.NoError(t, err)
	require.NoError(t, (&Datalake{Filesystem: fsClient}).RenameFile("src", "dst", nil))

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, logged.String(), "x-ms-copy-source")
	assert.Contains(t, logged.String(), "x-ms-rename-source")
	assert.NotContains(t, logged.String(), "SECRETSIGNATURE")
}
