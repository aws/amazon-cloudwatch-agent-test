// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package awsservice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
)

func newThrottlingServer(t *testing.T, throttles int32, success string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		if requests.Add(1) <= throttles {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"ThrottlingException","message":"Rate exceeded"}`))
			return
		}
		_, _ = w.Write([]byte(success))
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

var testCreds = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
	return aws.Credentials{AccessKeyID: "AKID", SecretAccessKey: "SECRET"}, nil
})

func newTestCwlClient(endpoint string) *cloudwatchlogs.Client {
	cfg := aws.Config{Region: "us-west-2", Credentials: testCreds}
	return newCwlClient(cfg, func(o *cloudwatchlogs.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.Retryer = retry.AddWithMaxBackoffDelay(o.Retryer, time.Millisecond)
	})
}

func TestCwlClientRetryerConfig(t *testing.T) {
	client := newCwlClient(aws.Config{Region: "us-west-2", Credentials: testCreds})
	retryer := client.Options().Retryer
	if got := retryer.MaxAttempts(); got != cwlRetryMaxAttempts {
		t.Fatalf("expected %d max attempts, got %d", cwlRetryMaxAttempts, got)
	}
	delay, err := retryer.RetryDelay(cwlRetryMaxAttempts-1, errors.New("throttled"))
	if err != nil {
		t.Fatalf("RetryDelay: %v", err)
	}
	if delay != cwlRetryMaxBackoff {
		t.Fatalf("expected the last retry delay to be %v, got %v", cwlRetryMaxBackoff, delay)
	}
}

func TestCwlClientRetryQuotaDisabled(t *testing.T) {
	const calls = 15
	srv, requests := newThrottlingServer(t, calls*cwlRetryMaxAttempts, `{}`)
	client := newTestCwlClient(srv.URL)

	for i := 0; i < calls; i++ {
		_, err := client.GetLogEvents(context.Background(), &cloudwatchlogs.GetLogEventsInput{
			LogGroupName:  aws.String("group"),
			LogStreamName: aws.String("stream"),
		})
		var maxAttempts *retry.MaxAttemptsError
		if !errors.As(err, &maxAttempts) {
			t.Fatalf("call %d: expected attempt exhaustion, got %v", i+1, err)
		}
	}
	if got := requests.Load(); got != calls*cwlRetryMaxAttempts {
		t.Fatalf("expected %d requests, got %d", calls*cwlRetryMaxAttempts, got)
	}
}

func TestCwlClientRetriesThrottling(t *testing.T) {
	const throttles = cwlRetryMaxAttempts - 1
	srv, requests := newThrottlingServer(t, throttles, `{"events":[],"nextForwardToken":"f/1"}`)
	client := newTestCwlClient(srv.URL)

	_, err := client.GetLogEvents(context.Background(), &cloudwatchlogs.GetLogEventsInput{
		LogGroupName:  aws.String("group"),
		LogStreamName: aws.String("stream"),
	})
	if err != nil {
		t.Fatalf("expected success after %d throttles, got %v", throttles, err)
	}
	if got := requests.Load(); got != throttles+1 {
		t.Fatalf("expected %d requests, got %d", throttles+1, got)
	}
}

func TestCwlClientGivesUpAfterMaxAttempts(t *testing.T) {
	srv, requests := newThrottlingServer(t, cwlRetryMaxAttempts, `{}`)
	client := newTestCwlClient(srv.URL)

	_, err := client.GetLogEvents(context.Background(), &cloudwatchlogs.GetLogEventsInput{
		LogGroupName:  aws.String("group"),
		LogStreamName: aws.String("stream"),
	})
	if err == nil {
		t.Fatal("expected error after exhausting attempts")
	}
	if got := requests.Load(); got != cwlRetryMaxAttempts {
		t.Fatalf("expected %d requests, got %d", cwlRetryMaxAttempts, got)
	}
}

func TestGetLogsSinceRetriesThrottling(t *testing.T) {
	srv, requests := newThrottlingServer(t, 4, `{"events":[{"message":"m","timestamp":1}],"nextForwardToken":"f/1"}`)
	orig, origInterval := CwlClient, getLogEventsPageInterval
	CwlClient, getLogEventsPageInterval = newTestCwlClient(srv.URL), 0
	t.Cleanup(func() { CwlClient, getLogEventsPageInterval = orig, origInterval })

	events, err := GetLogsSince("group", "stream", nil, nil)
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events across 2 pages, got %d", len(events))
	}
	if got := requests.Load(); got != 6 {
		t.Fatalf("expected 6 requests, got %d", got)
	}
}
