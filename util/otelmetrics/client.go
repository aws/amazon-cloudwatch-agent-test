// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
)

// TestConfig holds configuration for the OTEL integration test suite.
type TestConfig struct {
	Region         string
	Endpoint       string
	Timeout        time.Duration
	MaxRetries     int
	ClusterName    string
	AccountID      string
	SigningService string
}

// DefaultMaxConcurrency is the number of HTTP requests that one client has in flight at most.
const DefaultMaxConcurrency = 3

// OtelMetricsClient queries the OTLP PromQL API with SigV4 authentication.
type OtelMetricsClient struct {
	httpClient     *http.Client
	signer         *v4.Signer
	creds          aws.CredentialsProvider
	queryURL       string
	region         string
	signingService string
	maxRetries     int
	seriesLimit    int // endpoint's per-query series cap; 0 means defaultSeriesLimit
	// slots holds one token per HTTP request in flight, across every caller of the client.
	slots chan struct{}
	// sleep waits between retries; nil means sleepCtx.
	sleep func(ctx context.Context, d time.Duration) error
	// now gives the signing time; nil means time.Now.
	now func() time.Time
	// jitter returns a value in [0, 1) that spreads the retry backoff; nil means rand.Float64.
	jitter func() float64
}

type promqlResponse struct {
	Status   string     `json:"status"`
	Data     promqlData `json:"data"`
	Warnings []string   `json:"warnings"`
}

type promqlData struct {
	ResultType string         `json:"resultType"`
	Result     []promqlSeries `json:"result"`
}

type promqlSeries struct {
	Metric    map[string]string `json:"metric"`
	Value     []json.RawMessage `json:"value"`
	Histogram []json.RawMessage `json:"histogram"`
}

// NewClient creates an OtelMetricsClient from the given config.
func NewClient(ctx context.Context, config TestConfig) (*OtelMetricsClient, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(config.Region))
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}
	return &OtelMetricsClient{
		httpClient:     &http.Client{Timeout: config.Timeout},
		signer:         v4.NewSigner(),
		creds:          cfg.Credentials,
		queryURL:       config.Endpoint + "/api/v1/query",
		region:         config.Region,
		signingService: config.SigningService,
		maxRetries:     config.MaxRetries,
		slots:          make(chan struct{}, DefaultMaxConcurrency),
	}, nil
}

// Query executes a single PromQL instant query and returns parsed results. The endpoint caps
// results at 500 series, often without saying so; use QueryComplete when every series matters.
func (c *OtelMetricsClient) Query(ctx context.Context, promql string) ([]MetricResult, error) {
	results, truncated, err := c.queryAt(ctx, promql, "")
	if truncated {
		log.Printf("WARNING: result truncated by the endpoint series limit query=%s", promql)
	}
	return results, err
}

// queryAt runs one instant query, evaluated at evalTime when non-empty. It also returns
// whether the endpoint warned of truncation.
func (c *OtelMetricsClient) queryAt(ctx context.Context, promql, evalTime string) ([]MetricResult, bool, error) {
	params := url.Values{"query": {promql}}
	if evalTime != "" {
		params.Set("time", evalTime)
	}
	log.Printf("querying promql=%s", promql)

	raw, err := c.requestWithRetry(ctx, c.queryURL, params)
	if err != nil {
		return nil, false, err
	}
	results := c.parseResponse(raw)
	log.Printf("query returned count=%d", len(results))
	return results, hasTruncationWarning(raw.Warnings), nil
}

// hasTruncationWarning reports the endpoint's "results truncated due to series limit" warning.
// Aggregations carry it reliably; plain selectors only sometimes, so it is never proof of completeness.
func hasTruncationWarning(warnings []string) bool {
	for _, w := range warnings {
		if strings.Contains(strings.ToLower(w), "truncated") {
			return true
		}
	}
	return false
}

// MetricNames returns the distinct metric names present for the given PromQL matcher over [start, end].
// It uses the label-values endpoint, which (unlike the query and series endpoints) accepts a matcher
// without a concrete __name__, so a resource-scoped matcher enumerates every metric a run produced.
func (c *OtelMetricsClient) MetricNames(ctx context.Context, matcher string, start, end time.Time) ([]string, error) {
	namesURL := c.queryURL[:len(c.queryURL)-len("/query")] + "/label/__name__/values"
	params := url.Values{
		"match[]": {matcher},
		"start":   {fmt.Sprintf("%d", start.Unix())},
		"end":     {fmt.Sprintf("%d", end.Unix())},
	}
	raw, err := c.requestRawWithRetry(ctx, namesURL, params)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("parsing label values response: %w", err)
	}
	return resp.Data, nil
}

func (c *OtelMetricsClient) requestWithRetry(ctx context.Context, baseURL string, params url.Values) (*promqlResponse, error) {
	body, err := c.requestRawWithRetry(ctx, baseURL, params)
	if err != nil {
		return nil, err
	}
	var result promqlResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parsing JSON: %w", err)
	}
	return &result, nil
}

func (c *OtelMetricsClient) requestRawWithRetry(ctx context.Context, baseURL string, params url.Values) ([]byte, error) {
	rawURL := baseURL + "?" + params.Encode()
	var lastErr error
	var delay time.Duration
	for attempt := 0; attempt < c.maxRetries; attempt++ {
		if attempt > 0 {
			if err := c.wait(ctx, delay); err != nil {
				return nil, fmt.Errorf("%w while waiting to retry: %v", err, lastErr)
			}
		}
		resp, body, err := c.send(ctx, rawURL)
		var transportErr *transportError
		if errors.As(err, &transportErr) {
			lastErr = transportErr.err
			log.Printf("request failed attempt=%d error=%v", attempt+1, lastErr)
			delay = retryDelay("", attempt, time.Now(), c.jitterFunc())
			continue
		}
		if err != nil {
			return nil, err
		}

		// 429 is throttling, not a bad query: retry it like a server error.
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			lastErr = fmt.Errorf("server error %d: %s", resp.StatusCode, truncate(string(body), 200))
			log.Printf("server error, retrying status=%d attempt=%d", resp.StatusCode, attempt+1)
			delay = retryDelay(resp.Header.Get("Retry-After"), attempt, time.Now(), c.jitterFunc())
			continue
		}

		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
		}

		return body, nil
	}
	return nil, fmt.Errorf("all %d attempts failed: %w", c.maxRetries, lastErr)
}

// transportError is a failed round trip, which is worth retrying.
type transportError struct{ err error }

func (e *transportError) Error() string { return e.err.Error() }

// send makes one signed GET request. It holds one of the client's request slots from signing
// until the body is read, so every HTTP request of the client, at every shard level, counts
// against one limit, and a long wait for a slot does not age the signature.
func (c *OtelMetricsClient) send(ctx context.Context, rawURL string) (*http.Response, []byte, error) {
	// SHA256 of empty body for GET requests.
	const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	release, err := c.acquireSlot(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer release()

	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("creating request: %w", err)
	}
	creds, err := c.creds.Retrieve(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("retrieving credentials: %w", err)
	}
	if err := c.signer.SignHTTP(ctx, creds, req, emptyPayloadHash, c.signingService, c.region, c.clock()); err != nil {
		return nil, nil, fmt.Errorf("signing request: %w", err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, &transportError{err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("reading response: %w", err)
	}
	return resp, body, nil
}

// acquireSlot blocks until one of the client's request slots is free or ctx ends.
// A client without slots (built in a test) does not limit its requests.
func (c *OtelMetricsClient) acquireSlot(ctx context.Context) (release func(), err error) {
	if c.slots == nil {
		return func() {}, nil
	}
	select {
	case c.slots <- struct{}{}:
		return func() { <-c.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *OtelMetricsClient) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *OtelMetricsClient) jitterFunc() func() float64 {
	if c.jitter != nil {
		return c.jitter
	}
	return rand.Float64
}

func (c *OtelMetricsClient) wait(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	return sleepCtx(ctx, d)
}

// sleepCtx waits for d, or returns ctx.Err() as soon as ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// maxRetryAfter caps a server-requested wait so one throttled request cannot stall a suite.
const maxRetryAfter = 30 * time.Second

// retryDelay honors a Retry-After header (seconds or HTTP date) as given. Without one it backs
// off exponentially with equal jitter: a wait in [b/2, b) for b = 2^attempt seconds, so requests
// throttled together do not retry together, and the longest wait stays b. jitter returns [0, 1).
func retryDelay(retryAfter string, attempt int, now time.Time, jitter func() float64) time.Duration {
	var d time.Duration
	if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs >= 0 {
		d = time.Duration(secs) * time.Second
	} else if at, err := http.ParseTime(retryAfter); err == nil {
		d = at.Sub(now)
	} else {
		b := time.Duration(1<<attempt) * time.Second
		d = b/2 + time.Duration(jitter()*float64(b/2))
	}
	if d < 0 {
		d = 0
	}
	if d > maxRetryAfter {
		d = maxRetryAfter
	}
	return d
}

func (c *OtelMetricsClient) parseResponse(response *promqlResponse) []MetricResult {
	var results []MetricResult
	for _, series := range response.Data.Result {
		metricName := series.Metric["__name__"]
		labels := ParseLabels(series.Metric)

		if series.Histogram != nil && len(series.Histogram) >= 1 {
			var tsFloat float64
			if err := json.Unmarshal(series.Histogram[0], &tsFloat); err != nil {
				continue
			}
			ts := time.Unix(int64(tsFloat), int64((tsFloat-float64(int64(tsFloat)))*1e9))
			results = append(results, MetricResult{
				MetricName:  metricName,
				Labels:      labels,
				Timestamp:   ts,
				IsHistogram: true,
			})
			continue
		}

		if len(series.Value) < 2 {
			continue
		}

		var tsFloat float64
		if err := json.Unmarshal(series.Value[0], &tsFloat); err != nil {
			continue
		}
		var valStr string
		if err := json.Unmarshal(series.Value[1], &valStr); err != nil {
			continue
		}
		val, err := strconv.ParseFloat(valStr, 64)
		if err != nil {
			continue
		}

		ts := time.Unix(int64(tsFloat), int64((tsFloat-float64(int64(tsFloat)))*1e9))
		results = append(results, MetricResult{
			MetricName: metricName,
			Labels:     labels,
			Value:      val,
			Timestamp:  ts,
		})
	}
	return results
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// RangeResult holds a single time series from a range query.
type RangeResult struct {
	Labels     MetricLabels
	Timestamps []time.Time
	Values     []float64
}

type promqlRangeResponse struct {
	Status   string          `json:"status"`
	Data     promqlRangeData `json:"data"`
	Warnings []string        `json:"warnings"`
}

type promqlRangeData struct {
	ResultType string              `json:"resultType"`
	Result     []promqlRangeSeries `json:"result"`
}

type promqlRangeSeries struct {
	Metric map[string]string   `json:"metric"`
	Values [][]json.RawMessage `json:"values"`
}

// QueryRange executes a PromQL range query and returns time series with multiple samples.
func (c *OtelMetricsClient) QueryRange(ctx context.Context, promql string, start, end time.Time, step time.Duration) ([]RangeResult, error) {
	rangeURL := c.queryURL[:len(c.queryURL)-len("/query")] + "/query_range"
	params := url.Values{
		"query": {promql},
		"start": {fmt.Sprintf("%d", start.Unix())},
		"end":   {fmt.Sprintf("%d", end.Unix())},
		"step":  {fmt.Sprintf("%ds", int(step.Seconds()))},
	}

	rawBytes, err := c.requestRawWithRetry(ctx, rangeURL, params)
	if err != nil {
		return nil, err
	}

	var rangeResp promqlRangeResponse
	if err := json.Unmarshal(rawBytes, &rangeResp); err != nil {
		return nil, fmt.Errorf("parsing range response: %w", err)
	}
	if hasTruncationWarning(rangeResp.Warnings) {
		log.Printf("WARNING: range result truncated by the endpoint series limit query=%s", promql)
	}

	var results []RangeResult
	for _, series := range rangeResp.Data.Result {
		labels := ParseLabels(series.Metric)
		rr := RangeResult{Labels: labels}
		for _, pair := range series.Values {
			if len(pair) < 2 {
				continue
			}
			var tsFloat float64
			if err := json.Unmarshal(pair[0], &tsFloat); err != nil {
				continue
			}
			var valStr string
			if err := json.Unmarshal(pair[1], &valStr); err != nil {
				continue
			}
			val, err := strconv.ParseFloat(valStr, 64)
			if err != nil {
				continue
			}
			rr.Timestamps = append(rr.Timestamps, time.Unix(int64(tsFloat), 0))
			rr.Values = append(rr.Values, val)
		}
		results = append(results, rr)
	}
	return results, nil
}
