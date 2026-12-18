// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type checksumTransportFunc func(*http.Request) (*http.Response, error)

func (f checksumTransportFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestWriteFromFileOmitsUnavailableMD5(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))
	for _, tt := range []struct {
		name        string
		updateMD5   bool
		checksumErr bool
	}{
		{name: "checksum disabled"},
		{name: "checksum read fails", updateMD5: true, checksumErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			uploads := 0
			client, err := container.NewClientWithNoCredential("http://localhost/account/container", &container.ClientOptions{
				ClientOptions: azcore.ClientOptions{
					Retry: policy.RetryOptions{MaxRetries: -1},
					Transport: checksumTransportFunc(func(req *http.Request) (*http.Response, error) {
						uploads++
						for name := range req.Header {
							assert.False(t, strings.EqualFold(name, "x-ms-blob-content-md5"), "unexpected MD5 upload header")
						}
						w := httptest.NewRecorder()
						w.WriteHeader(http.StatusCreated)
						return w.Result(), nil
					}),
				},
			})
			require.NoError(t, err)
			bb := &BlockBlob{}
			require.NoError(t, bb.Configure(AzStorageConfig{maxConcurrency: 8, updateMD5: tt.updateMD5}))
			bb.Container = client

			flags := os.O_CREATE | os.O_RDWR
			if tt.checksumErr {
				flags = os.O_CREATE | os.O_WRONLY
			}
			file, err := os.OpenFile(filepath.Join(t.TempDir(), "upload"), flags, 0600)
			require.NoError(t, err)
			defer file.Close()
			if tt.checksumErr {
				// Stat and seek work on the sparse file, but hashing a write-only descriptor fails.
				// The fake transport inspects the upload without reading its request body.
				require.NoError(t, file.Truncate(blockblob.MaxUploadBlobBytes))
				_, err = common.GetMD5(file)
				require.Error(t, err)
			} else {
				_, err = file.WriteString("data")
				require.NoError(t, err)
			}
			require.NoError(t, bb.WriteFromFile("f", nil, nil, file))
			assert.Equal(t, 1, uploads)
		})
	}
}
