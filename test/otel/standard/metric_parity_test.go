//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package standard

import (
	_ "embed"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

//go:embed testdata/ksm_golden.txt
var ksmGolden string

// ksmGoldenList is the parsed testdata/ksm_golden.txt: collector -> sentinel metric.
type ksmGoldenList struct {
	required    map[string]string
	conditional map[string]string
}

func parseKSMGolden(text string) (ksmGoldenList, error) {
	g := ksmGoldenList{required: map[string]string{}, conditional: map[string]string{}}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return g, fmt.Errorf("line %d: want \"<collector> <metric>\", got %q", i+1, line)
		}
		if c, ok := strings.CutPrefix(f[0], "?"); ok {
			g.conditional[c] = f[1]
		} else {
			g.required[f[0]] = f[1]
		}
	}
	return g, nil
}

// absent returns "collector (metric)" for each entry whose metric is not in published.
func absent(entries map[string]string, published map[string]bool) []string {
	var out []string
	for c, m := range entries {
		if !published[m] {
			out = append(out, c+" ("+m+")")
		}
	}
	sort.Strings(out)
	return out
}

// TestKSMPublishedNamesMatchGolden checks every required KSM collector in
// testdata/ksm_golden.txt has its sentinel metric published by the
// kube-state-metrics pipeline for this cluster.
func TestKSMPublishedNamesMatchGolden(t *testing.T) {
	golden, err := parseKSMGolden(ksmGolden)
	require.NoError(t, err, "parsing testdata/ksm_golden.txt")
	require.NotEmpty(t, golden.required, "golden list has no required collector")

	names := otelmetrics.PublishedMetricNames(t, queryCache,
		map[string]string{otelmetrics.PipelineFilter: "kube-state-metrics"}, 30*time.Minute)
	published := make(map[string]bool, len(names))
	for _, n := range names {
		published[n] = true
	}
	t.Logf("kube-state-metrics pipeline published %d metric name(s)", len(names))
	if missing := absent(golden.conditional, published); len(missing) > 0 {
		t.Logf("conditional collectors absent (not a failure): %v", missing)
	}
	require.Empty(t, absent(golden.required, published), "KSM collectors with no published sentinel metric")
}
