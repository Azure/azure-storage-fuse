// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
)

type mockTransport struct{}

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
	assert := assert.New(s.T())

	// Limit 100 bytes/sec. Burst will be 100 * 10 = 1000 bytes.
	p := newRateLimitingPolicy(100, -1)
	pipeline := runtime.NewPipeline("test", "v1", runtime.PipelineOptions{
		PerRetry: []policy.Policy{p},
	}, &policy.ClientOptions{Transport: &mockTransport{}})

	req, err := runtime.NewRequest(context.Background(), http.MethodGet, "http://localhost")
	assert.NoError(err)

	req.Raw().Header["Range"] = []string{"bytes=0-99"} // 100 bytes

	// Consume burst (10 requests of 100 bytes = 1000 bytes)
	for i := 0; i < 10; i++ {
		_, err := pipeline.Do(req)
		assert.NoError(err)
	}

	// Next request of 100 bytes should be delayed by ~1 sec
	start := time.Now()
	_, err = pipeline.Do(req)
	assert.NoError(err)
	duration := time.Since(start)

	assert.GreaterOrEqual(duration, 900*time.Millisecond, "Expected delay of ~1s, got %v", duration)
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

func (s *policiesTestSuite) TestRateLimitingPolicy_BandwidthLimit_XMsRange() {
	assert := assert.New(s.T())

	// Limit 100 bytes/sec. Burst 1000 bytes.
	p := newRateLimitingPolicy(100, -1)
	pipeline := runtime.NewPipeline("test", "v1", runtime.PipelineOptions{
		PerRetry: []policy.Policy{p},
	}, &policy.ClientOptions{Transport: &mockTransport{}})

	req, _ := runtime.NewRequest(context.Background(), http.MethodGet, "http://localhost")
	req.Raw().Header["x-ms-range"] = []string{"bytes=0-99"} // 100 bytes

	// Consume burst
	for i := 0; i < 10; i++ {
		_, err := pipeline.Do(req)
		assert.NoError(err)
	}

	// Next request should be delayed
	start := time.Now()
	_, err := pipeline.Do(req)
	assert.NoError(err)
	duration := time.Since(start)

	assert.GreaterOrEqual(duration, 900*time.Millisecond, "Expected delay of ~1s, got %v", duration)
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

func (s *policiesTestSuite) TestRateLimitingPolicy_BandwidthLimit_RangeLargerThanBurst() {
	assert := assert.New(s.T())

	// Limit 1000 bytes/sec, burst 10000 bytes. A range larger than the burst waits instead of failing.
	p := newRateLimitingPolicy(1000, -1)
	pipeline := runtime.NewPipeline("test", "v1", runtime.PipelineOptions{
		PerRetry: []policy.Policy{p},
	}, &policy.ClientOptions{Transport: &mockTransport{}})

	req, err := runtime.NewRequest(context.Background(), http.MethodGet, "http://localhost")
	assert.NoError(err)
	req.Raw().Header["x-ms-range"] = []string{"bytes=0-10099"} // 10100 bytes

	start := time.Now()
	_, err = pipeline.Do(req)
	assert.NoError(err)
	duration := time.Since(start)

	// The 100 bytes beyond the burst take 0.1 seconds
	assert.GreaterOrEqual(duration, 90*time.Millisecond, "Expected delay of ~0.1s, got %v", duration)
}

func (s *policiesTestSuite) TestRateLimitingPolicy_BandwidthLimit_UnparsableRange() {
	assert := assert.New(s.T())

	p := newRateLimitingPolicy(1000, -1)
	pipeline := runtime.NewPipeline("test", "v1", runtime.PipelineOptions{
		PerRetry: []policy.Policy{p},
	}, &policy.ClientOptions{Transport: &mockTransport{}})

	req, err := runtime.NewRequest(context.Background(), http.MethodGet, "http://localhost")
	assert.NoError(err)
	req.Raw().Header["x-ms-range"] = []string{"bytes=100-"} // open ended

	// The limiter can not size the download, but it lets it through instead of failing it
	_, err = pipeline.Do(req)
	assert.NoError(err)
}

func TestPoliciesSuite(t *testing.T) {
	suite.Run(t, new(policiesTestSuite))
}
