// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package telemetry

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

type pipelineFailureTransport func(*http.Request) (*http.Response, error)

func (f pipelineFailureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPipelineStartFailureStage(t *testing.T) {
	for _, tc := range []struct{ stage, want string }{
		{stage: "pipeline_initialization", want: "pipeline_start"},
		{stage: "fuse_initialization", want: "fuse_initialization"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			events := make(chan envelope, 2)
			s, err := Start(Options{
				ConnectionString: "InstrumentationKey=test;IngestionEndpoint=https://test.in.applicationinsights.azure.com",
				HTTPClient: &http.Client{Transport: pipelineFailureTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					var batch []envelope
					if err := json.NewDecoder(req.Body).Decode(&batch); err != nil {
						return nil, err
					}
					for _, event := range batch {
						select {
						case events <- event:
						default:
							t.Error("unexpected extra result")
						}
					}
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})},
			})
			require.NoError(t, err)
			t.Cleanup(s.Close)

			Stage(tc.stage)
			PipelineStartFailed()
			Ready(nil)
			s.Close()

			require.Len(t, events, 1)
			result := (<-events).Data.Data
			require.Equal(t, float64(0), result.Measurements["result"])
			require.Equal(t, tc.want, result.Properties["failure_stage"])
			require.Equal(t, "component_start_failed", result.Properties["error_category"])
		})
	}
}
