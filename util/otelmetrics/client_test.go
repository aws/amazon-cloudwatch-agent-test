// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetryDelay(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		header  string
		attempt int
		jitter  float64
		want    time.Duration
	}{
		// Without Retry-After: a wait in [b/2, b) for b = 2^attempt seconds.
		{"", 0, 0, 500 * time.Millisecond},
		{"", 0, 0.5, 750 * time.Millisecond},
		{"", 2, 0, 2 * time.Second},
		{"", 2, 0.999, 3998 * time.Millisecond},
		{"not-a-delay", 1, 0.5, 1500 * time.Millisecond},
		{"", 6, 0.999, maxRetryAfter},
		// Retry-After is used as given, with no jitter.
		{"0", 2, 0.9, 0},
		{"5", 0, 0.9, 5 * time.Second},
		{"120", 0, 0.9, maxRetryAfter},
		{now.Add(3 * time.Second).Format(http.TimeFormat), 0, 0.9, 3 * time.Second},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0, 0.9, 0},
	} {
		jitter := func() float64 { return tc.jitter }
		assert.Equal(t, tc.want, retryDelay(tc.header, tc.attempt, now, jitter), "Retry-After %q attempt %d jitter %v", tc.header, tc.attempt, tc.jitter)
	}
}

func TestQuery_BackoffWithoutRetryAfterIsJittered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := newTestClient(srv.URL)
	c.maxRetries = 3
	fracs := []float64{0.25, 0.75, 0} // the last failed attempt also draws one
	c.jitter = func() float64 {
		f := fracs[0]
		fracs = fracs[1:]
		return f
	}
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}

	_, err := c.Query(context.Background(), "up")
	require.Error(t, err)
	assert.Equal(t, []time.Duration{625 * time.Millisecond, 1750 * time.Millisecond}, waits,
		"each wait is b/2 plus the jitter share of b/2, for b = 1 s and 2 s")
}

func TestQuery_ThrottledRequestWaitsForRetryAfter(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "throttled", http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer srv.Close()
	c := newTestClient(srv.URL)
	c.maxRetries = 2
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}

	_, err := c.Query(context.Background(), "up")
	require.NoError(t, err)
	assert.EqualValues(t, 2, atomic.LoadInt32(&calls))
	assert.Equal(t, []time.Duration{0}, waits, "Retry-After: 0 replaces the 1 s backoff")
}

func TestQuery_CancelledContextEndsRetryWait(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Retry-After", "30")
		http.Error(w, "throttled", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := newTestClient(srv.URL) // c.sleep stays nil, so the real retry wait runs
	c.maxRetries = 3
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := c.Query(ctx, "up")
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "got %v", err)
	assert.EqualValues(t, 1, atomic.LoadInt32(&calls), "the wait is cut short, with no further attempt")
	assert.Less(t, time.Since(start), 10*time.Second, "the 30 s Retry-After wait must end when ctx does")
}

func TestQuery_SignsAfterGettingSlot(t *testing.T) {
	signed := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signed <- r.Header.Get("X-Amz-Date")
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer srv.Close()
	c := newTestClient(srv.URL)
	c.slots = make(chan struct{}, 1)
	signingTime := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	var slotsHeld []int
	c.now = func() time.Time {
		// The request is the client's only one, so it holds the slot exactly when it signs after acquiring it.
		slotsHeld = append(slotsHeld, len(c.slots))
		return signingTime
	}

	_, err := c.Query(context.Background(), "up")
	require.NoError(t, err)
	assert.Equal(t, []int{1}, slotsHeld, "the request signs once, while it holds its slot")
	assert.Equal(t, signingTime.Format("20060102T150405Z"), <-signed, "the signature uses the client's clock")
}

func TestQuery_RetriesAfterTransportError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			conn.Close() // the first attempt gets no response at all
			return
		}
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer srv.Close()
	c := newTestClient(srv.URL)
	c.maxRetries = 2
	c.jitter = func() float64 { return 0 }
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}

	_, err := c.Query(context.Background(), "up")
	require.NoError(t, err)
	assert.EqualValues(t, 2, atomic.LoadInt32(&calls))
	assert.Equal(t, []time.Duration{500 * time.Millisecond}, waits, "one backoff wait before the second attempt")
}

func TestQuery_CancelledContextEndsSlotWait(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
	}))
	defer srv.Close()
	c := newTestClient(srv.URL)
	c.slots = make(chan struct{}, 1)
	c.slots <- struct{}{} // the test holds the only slot
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error)
	go func() {
		_, err := c.Query(ctx, "up")
		done <- err
	}()
	cancel()

	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the request still waits for a slot after its context ended")
	}
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
	assert.EqualValues(t, 0, atomic.LoadInt32(&calls), "no request is sent without a slot")
}
