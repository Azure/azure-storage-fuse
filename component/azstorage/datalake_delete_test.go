// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/filesystem"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The service deletes a directory with its children only on a recursive delete, which must not be what rmdir asks for.
func TestDatalakeDeleteDirectoryIsNotRecursive(t *testing.T) {
	require.NoError(t, log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()}))

	for _, tt := range []struct {
		name     string
		status   int
		code     string
		expected error
	}{
		{name: "empty directory", status: http.StatusOK},
		{name: "DFS directory not empty", status: http.StatusConflict, code: string(directoryNotEmpty), expected: syscall.ENOTEMPTY},
		{name: "Blob directory not empty", status: http.StatusConflict, code: string(directoryIsNotEmpty), expected: syscall.ENOTEMPTY},
		{name: "unrelated conflict", status: http.StatusConflict, code: "PathAlreadyExists"},
		{name: "missing directory", status: http.StatusNotFound, code: "PathNotFound", expected: syscall.ENOENT},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				assert.Equal(t, http.MethodDelete, r.Method)
				assert.Equal(t, "/container/parent/dir", r.URL.Path)
				assert.Equal(t, "false", r.URL.Query().Get("recursive"))
				if tt.code != "" {
					writeCreateFileStorageError(w, tt.status, tt.code)
					return
				}
				w.WriteHeader(tt.status)
			}))
			defer server.Close()

			client, err := filesystem.NewClientWithNoCredential(strings.Replace(server.URL, "127.0.0.1", "localhost", 1)+"/container", nil)
			require.NoError(t, err)
			dl := &Datalake{Filesystem: client}

			err = dl.DeleteDirectory("parent/dir")
			switch {
			case tt.expected != nil:
				require.ErrorIs(t, err, tt.expected)
			case tt.code != "":
				var responseErr *azcore.ResponseError
				require.ErrorAs(t, err, &responseErr)
				assert.Equal(t, tt.code, responseErr.ErrorCode)
			default:
				require.NoError(t, err)
			}
			assert.Equal(t, 1, requests)
		})
	}
}
