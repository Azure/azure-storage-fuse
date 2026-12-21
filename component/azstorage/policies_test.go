// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type mockTransport struct{}

type testTransportFunc func(*http.Request) (*http.Response, error)

func (f testTransportFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (m *mockTransport) Do(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200}, nil
}

type policiesTestSuite struct {
	suite.Suite
}

func (s *policiesTestSuite) SetupTest() {
	// Initialize the logger
	err := log.SetDefaultLogger("silent", common.LogConfig{Level: common.ELogLevel.LOG_DEBUG()})
	if err != nil {
		panic("Unable to set silent logger as default.")
	}
}

func (s *policiesTestSuite) TearDownTest() {
	_ = log.Destroy()
}

func (s *policiesTestSuite) TestRateLimitingPolicy_OpsLimit() {
	assert := assert.New(s.T())

	// Limit to 1 op/sec. Burst will be 1 * 10 = 10 ops.
	p := newRateLimitingPolicy(-1, 1)
	pipeline := runtime.NewPipeline("test", "v1", runtime.PipelineOptions{
		PerRetry: []policy.Policy{p},
	}, &policy.ClientOptions{Transport: &mockTransport{}})

	req, err := runtime.NewRequest(context.Background(), http.MethodGet, "http://localhost")
	assert.NoError(err)

	// Consume burst
	for i := 0; i < 10; i++ {
		_, err := pipeline.Do(req)
		assert.NoError(err)
	}

	// Next request should be delayed by ~1 sec
	start := time.Now()
	_, err = pipeline.Do(req)
	assert.NoError(err)
	duration := time.Since(start)

	// It should take at least 1 second (minus some tolerance)
	assert.GreaterOrEqual(duration, 900*time.Millisecond, "Expected delay of ~1s, got %v", duration)
}

func (s *policiesTestSuite) TestRateLimitingPolicy_BandwidthLimit() {
	for _, tt := range []struct {
		name        string
		headerName  string
		rangeHeader string
		status      int
		blobType    string
		wantDelay   time.Duration
	}{
		{name: "bounded", headerName: "X-Ms-Range", rangeHeader: "BYTES=0-1099", status: http.StatusPartialContent, wantDelay: time.Second},
		{name: "open-ended", headerName: "x-ms-range", rangeHeader: "bytes=500-", status: http.StatusPartialContent, wantDelay: time.Second},
		{name: "whole blob", status: http.StatusOK, blobType: "BlockBlob", wantDelay: time.Second},
		{name: "listing", status: http.StatusOK},
	} {
		s.Run(tt.name, func() {
			synctest.Test(s.T(), func(t *testing.T) {
				payload := strings.Repeat("x", 1100)
				transport := testTransportFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tt.status,
						Header:     http.Header{"X-Ms-Blob-Type": {tt.blobType}},
						Body:       io.NopCloser(strings.NewReader(payload)),
					}, nil
				})
				pipeline := newBandwidthTestPipeline(transport)
				req, err := runtime.NewRequest(context.Background(), http.MethodGet, "http://localhost/blob")
				require.NoError(t, err)
				runtime.SkipBodyDownload(req)
				if tt.rangeHeader != "" {
					req.Raw().Header[tt.headerName] = []string{tt.rangeHeader}
				}

				start := time.Now()
				resp, err := pipeline.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				assert.Zero(t, time.Since(start), "transport should run without waiting for bandwidth")

				data, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				assert.Equal(t, payload, string(data))
				assert.Equal(t, tt.wantDelay, time.Since(start))
			})
		})
	}
}

func newBandwidthTestPipeline(transport policy.Transporter) runtime.Pipeline {
	return runtime.NewPipeline("test", "v1", runtime.PipelineOptions{
		PerRetry: []policy.Policy{newRateLimitingPolicy(100, -1)},
	}, &policy.ClientOptions{Transport: transport, Retry: policy.RetryOptions{MaxRetries: -1}})
}

func (s *policiesTestSuite) TestRateLimitingPolicy_NoLimit() {
	assert := assert.New(s.T())

	p := newRateLimitingPolicy(-1, -1)
	pipeline := runtime.NewPipeline("test", "v1", runtime.PipelineOptions{
		PerRetry: []policy.Policy{p},
	}, &policy.ClientOptions{Transport: &mockTransport{}})

	req, _ := runtime.NewRequest(context.Background(), http.MethodGet, "http://localhost")
	req.Raw().Header["Range"] = []string{"bytes=0-99"}

	start := time.Now()
	for i := 0; i < 20; i++ {
		_, err := pipeline.Do(req)
		assert.NoError(err)
	}
	duration := time.Since(start)

	// Should be very fast
	assert.Less(duration, 100*time.Millisecond, "Expected fast execution, got %v", duration)
}

func (s *policiesTestSuite) TestRateLimitingPolicy_BandwidthLimit_SkipNonGet() {
	assert := assert.New(s.T())

	// Limit 100 bytes/sec. burst 1000.
	p := newRateLimitingPolicy(100, -1)
	pipeline := runtime.NewPipeline("test", "v1", runtime.PipelineOptions{
		PerRetry: []policy.Policy{p},
	}, &policy.ClientOptions{Transport: &mockTransport{}})

	// Create requests for checkable methods
	methods := []string{http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodHead}

	for _, method := range methods {
		req, _ := runtime.NewRequest(context.Background(), method, "http://localhost")
		// Even if we have a range header that implies a large payload
		// the policy should ignore it because it's not GET.
		req.Raw().Header["Range"] = []string{"bytes=0-999"} // 1000 bytes

		start := time.Now()
		// Execute multiple times - if limited, this would take ~10 seconds (1000 bytes * 10 / 100 bytes/sec)
		// But since we are skipping non-GET, it should be instant.
		for i := 0; i < 11; i++ {
			_, err := pipeline.Do(req)
			assert.NoError(err)
		}
		duration := time.Since(start)

		// Each request should be effectively instant, so total should be very fast
		assert.Less(duration, 100*time.Millisecond, "Expected fast execution for method %s, got %v", method, duration)
	}
}

func (s *policiesTestSuite) TestRateLimitingPolicy_FailedTransportDoesNotSpendBandwidth() {
	synctest.Test(s.T(), func(t *testing.T) {
		transportErr := errors.New("connection failed before sending request")
		transport := testTransportFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/failed" {
				return nil, transportErr
			}
			return &http.Response{
				StatusCode: http.StatusPartialContent,
				Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", 1000))),
			}, nil
		})
		pipeline := newBandwidthTestPipeline(transport)
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		req, err := runtime.NewRequest(ctx, http.MethodGet, "http://localhost/failed")
		require.NoError(t, err)
		runtime.SkipBodyDownload(req)
		req.Raw().Header["x-ms-range"] = []string{"bytes=0-1099"}
		_, err = pipeline.Do(req)
		require.ErrorIs(t, err, transportErr)

		req, err = runtime.NewRequest(ctx, http.MethodGet, "http://localhost/next")
		require.NoError(t, err)
		runtime.SkipBodyDownload(req)
		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		n, err := io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		assert.EqualValues(t, 1000, n, "the failed request must leave the entire burst available")
	})
}

func (s *policiesTestSuite) TestRateLimitingPolicy_CanceledReadReleasesPendingBandwidth() {
	synctest.Test(s.T(), func(t *testing.T) {
		transport := testTransportFunc(func(req *http.Request) (*http.Response, error) {
			size := 100
			if req.URL.Path == "/first" {
				size = 1100
			}
			return &http.Response{
				StatusCode: http.StatusPartialContent,
				Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", size))),
			}, nil
		})
		pipeline := newBandwidthTestPipeline(transport)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := runtime.NewRequest(ctx, http.MethodGet, "http://localhost/first")
		require.NoError(t, err)
		runtime.SkipBodyDownload(req)
		resp, err := pipeline.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		_, err = io.ReadFull(resp.Body, make([]byte, 1000))
		require.NoError(t, err)

		done := make(chan error, 1)
		go func() {
			_, err := resp.Body.Read(make([]byte, 100))
			done <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)

		req, err = runtime.NewRequest(context.Background(), http.MethodGet, "http://localhost/next")
		require.NoError(t, err)
		runtime.SkipBodyDownload(req)
		resp, err = pipeline.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		start := time.Now()
		n, err := io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		assert.EqualValues(t, 100, n)
		assert.Equal(t, time.Second, time.Since(start), "only the bytes already delivered should be charged")
	})
}

func TestPoliciesSuite(t *testing.T) {
	suite.Run(t, new(policiesTestSuite))
}
