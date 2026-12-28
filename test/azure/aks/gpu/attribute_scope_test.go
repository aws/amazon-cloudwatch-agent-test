//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package gpu

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

// TestDCGMDeprecatedSemconvAttributesRemoved asserts the dcgm pipeline deletes the
// deprecated semantic-convention attributes the Prometheus receiver injects, on the metrics of both scrape
// paths (the chart's exporter and AKS's host exporter). It is the managed-GPU copy of the EKS test of the same name in test/otel/gpu.
//
// url.scheme is not asserted present here. GPU nodes carry enough labels to reach
// max_total_attributes, and the attribute-limit processor then drops by tier.
func TestDCGMDeprecatedSemconvAttributesRemoved(t *testing.T) {
	t.Parallel()
	for _, metricName := range managedDCGMMetricNamesList {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (no GPU nodes?)", metricName)
			require.NoError(t, otelmetrics.CheckDeprecatedSemconvRemoved(metricName, results))
		})
	}
}

// TestDCGMRawLabelsOnlyAtDatapointScope asserts the raw Prometheus labels the dcgm
// groupbyattrs processor lifts to resource scope are not left there. The chart's exporter attributes the
// burned GPU to a pod and keeps the raw keys at datapoint scope; this checks the resource side for both paths. It is the
// managed-GPU copy of the EKS test of the same name in test/otel/gpu.
func TestDCGMRawLabelsOnlyAtDatapointScope(t *testing.T) {
	t.Parallel()
	rawKeys := []string{"pod", "namespace", "container"}
	for _, metricName := range managedDCGMMetricNamesList {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (no GPU nodes?)", metricName)
			require.NoError(t, otelmetrics.CheckRawLabelsNotAtResourceScope(metricName, results, rawKeys))
		})
	}
}
