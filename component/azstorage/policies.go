// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"

	"golang.org/x/time/rate"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
)

// blobfuseTelemetryPolicy is a custom pipeline policy to prepend the blobfuse user agent string to the one coming from SDK.
// This is added in the PerCallPolicies which executes after the SDK's default telemetry policy.
type blobfuseTelemetryPolicy struct {
	telemetryValue string
}

// newBlobfuseTelemetryPolicy creates an object which prepends the blobfuse user agent string to the User-Agent request header
func newBlobfuseTelemetryPolicy(telemetryValue string) policy.Policy {
	return &blobfuseTelemetryPolicy{telemetryValue: telemetryValue}
}

func (p blobfuseTelemetryPolicy) Do(req *policy.Request) (*http.Response, error) {
	userAgent := p.telemetryValue

	// prepend the blobfuse user agent string
	if ua := req.Raw().Header.Get(common.UserAgentHeader); ua != "" {
		userAgent = fmt.Sprintf("%s %s", userAgent, ua)
	}
	req.Raw().Header.Set(common.UserAgentHeader, userAgent)
	return req.Next()
}

// ---------------------------------------------------------------------------------------------------------------------------------------------------
// Policy to override the service version if requested by user
type serviceVersionPolicy struct {
	serviceApiVersion string
}

func newServiceVersionPolicy(version string) policy.Policy {
	return &serviceVersionPolicy{
		serviceApiVersion: version,
	}
}

func (r *serviceVersionPolicy) Do(req *policy.Request) (*http.Response, error) {
	req.Raw().Header["x-ms-version"] = []string{r.serviceApiVersion}
	return req.Next()
}

// ---------------------------------------------------------------------------------------------------------------------------------------------------
// Policy to limit the rate of requests
type rateLimitingPolicy struct {
	ingressBandwidthLimiter *rate.Limiter
	opsLimiter              *rate.Limiter
}

func newRateLimitingPolicy(readBytesPerSec int64, opsPerSec int64) policy.Policy {
	p := &rateLimitingPolicy{}

	// Use 10 second window for burst size calculation for rate limiter.
	// This allows for short bursts while still enforcing the average rate over a reasonable time period.
	// A larger window size would allow larger bursts but would be less effective at limiting short term spikes.
	// A smaller window size would limit bursts more but could lead to underutilization of available bandwidth/ops.
	// 10 seconds is a reasonable compromise between these factors.
	// Note: The burst size is the maximum number of tokens that can be accumulated in the bucket.
	// Therefore, a larger burst size allows for larger bursts of traffic,
	// but does not affect the average rate over time.
	// Users can adjust the bytesPerSec and opsPerSec values to fine-tune the rate limiting behavior as needed.
	// For example, setting a higher bytesPerSec value will allow for higher average bandwidth,
	// while setting a lower opsPerSec value will limit the number of operations per second.
	const windowSize = 10

	if readBytesPerSec > 0 {
		burst := math.MaxInt
		if readBytesPerSec <= math.MaxInt/windowSize {
			burst = int(readBytesPerSec) * windowSize
		}

		p.ingressBandwidthLimiter = rate.NewLimiter(rate.Limit(readBytesPerSec), burst)
		log.Info("RateLimitingPolicy : Bandwidth limit set to %d bytes/sec with burst size of %d bytes",
			readBytesPerSec, burst)
	}

	if opsPerSec > 0 {
		opsBurstSize := opsPerSec * int64(windowSize)
		burst := int(opsBurstSize)
		if opsBurstSize > int64(math.MaxInt) {
			burst = math.MaxInt
		}

		p.opsLimiter = rate.NewLimiter(rate.Limit(opsPerSec), burst)
		log.Info("RateLimitingPolicy : Ops limit set to %d ops/sec with burst size of %d ops",
			opsPerSec, burst)
	}

	return p
}

func (p *rateLimitingPolicy) Do(req *policy.Request) (*http.Response, error) {
	ctx := req.Raw().Context()

	// Limit operations per second
	if p.opsLimiter != nil {
		// Wait for 1 token
		err := p.opsLimiter.Wait(ctx)
		if err != nil {
			log.Err("RateLimitingPolicy : Ops limit wait failed [%s]", err.Error())
			return nil, err
		}
	}

	resp, err := req.Next()
	if err != nil {
		return resp, err
	}
	// A full blob download returns 200 with x-ms-blob-type. Do not throttle lists or error bodies.
	if p.ingressBandwidthLimiter != nil && req.Raw().Method == http.MethodGet && resp.Body != nil &&
		(resp.StatusCode == http.StatusPartialContent ||
			resp.StatusCode == http.StatusOK && resp.Header.Get("x-ms-blob-type") != "") {
		resp.Body = &rateLimitedBody{ReadCloser: resp.Body, ctx: ctx, limiter: p.ingressBandwidthLimiter}
	}
	return resp, nil
}

type rateLimitedBody struct {
	io.ReadCloser
	ctx     context.Context
	limiter *rate.Limiter
}

func (b *rateLimitedBody) Read(buf []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	// Bound read-ahead, and charge only the bytes the transport actually returned.
	n, err := b.ReadCloser.Read(buf[:min(len(buf), b.limiter.Burst(), 32*1024)])
	if n > 0 {
		if waitErr := b.limiter.WaitN(b.ctx, n); waitErr != nil {
			log.Err("RateLimitingPolicy : Bandwidth limit wait failed [%s]", waitErr.Error())
			return 0, waitErr
		}
	}
	return n, err
}
