// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package awsservice

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
)

const (
	cwlRetryMaxAttempts = 10
	// Worst case about 2 minutes per fully throttled call.
	cwlRetryMaxBackoff = 20 * time.Second
)

// noRetryQuota disables the client-wide retry quota.
type noRetryQuota struct{}

func (noRetryQuota) GetToken(context.Context, uint) (func() error, error) {
	return func() error { return nil }, nil
}

func (noRetryQuota) AddTokens(uint) error { return nil }

func newCwlRetryer() aws.Retryer {
	return retry.NewStandard(func(o *retry.StandardOptions) {
		o.MaxAttempts = cwlRetryMaxAttempts
		o.MaxBackoff = cwlRetryMaxBackoff
		o.RateLimiter = noRetryQuota{}
	})
}

func newCwlClient(cfg aws.Config, optFns ...func(*cloudwatchlogs.Options)) *cloudwatchlogs.Client {
	return cloudwatchlogs.NewFromConfig(cfg, append([]func(*cloudwatchlogs.Options){
		func(o *cloudwatchlogs.Options) {
			o.Retryer = newCwlRetryer()
		},
	}, optFns...)...)
}
