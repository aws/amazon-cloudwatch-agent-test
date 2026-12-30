//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package gpu_operator

import "github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"

// filterByHostType returns only results whose resource hostTypeAttr matches the given node pool
// name (see hostTypeAttr's own comment for why this is a node pool name, not host.type).
func filterByHostType(results []otelmetrics.MetricResult, nodePool string) []otelmetrics.MetricResult {
	var out []otelmetrics.MetricResult
	for _, r := range results {
		if r.Labels.Resource[hostTypeAttr] == nodePool {
			out = append(out, r)
		}
	}
	return out
}
