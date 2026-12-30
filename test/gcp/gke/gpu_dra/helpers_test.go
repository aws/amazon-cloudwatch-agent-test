//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package gpu_dra

import (
	"sort"
	"strings"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

// escapePromQL escapes a string value for safe use inside PromQL label matches.
func escapePromQL(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
}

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

// uniqueDatapointValues returns the sorted unique non-empty values of a
// datapoint-level attribute across all results.
func uniqueDatapointValues(results []otelmetrics.MetricResult, attr string) []string {
	seen := make(map[string]struct{})
	for _, r := range results {
		if v, ok := r.Labels.Datapoint[attr]; ok && v != "" {
			seen[v] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}
