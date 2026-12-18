// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cmd

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Azure/azure-storage-fuse/v2/internal/telemetry"
	"github.com/stretchr/testify/require"
)

type mountFailureTransport func(*http.Request) (*http.Response, error)

func (f mountFailureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestMountValidationFailureStage(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ path, message, stage string }{
		{filepath.Join(dir, "missing"), "mount directory does not exist", "mount_path_validation"},
		{dir, "invalid log level", "mount_setup"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			stages := make(chan string, 1)
			s, err := telemetry.Start(telemetry.Options{
				ConnectionString: "InstrumentationKey=test;IngestionEndpoint=https://test.in.applicationinsights.azure.com",
				HTTPClient: &http.Client{Transport: mountFailureTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					var events []struct {
						Data struct {
							BaseData struct {
								Properties map[string]string
							}
						}
					}
					if err := json.NewDecoder(req.Body).Decode(&events); err != nil {
						return nil, err
					}
					if len(events) == 1 {
						stages <- events[0].Data.BaseData.Properties["failure_stage"]
					}
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})},
			})
			require.NoError(t, err)
			t.Cleanup(s.Close)

			opts := mountOptions{MountPath: tc.path, Logging: LogOptions{LogLevel: "not-a-log-level"}}
			telemetry.Stage("mount_path_validation")
			require.ErrorContains(t, opts.validate(false), tc.message)
			s.Close()
			require.Len(t, stages, 1)
			require.Equal(t, tc.stage, <-stages)
		})
	}
}
