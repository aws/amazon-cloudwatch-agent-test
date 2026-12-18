//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package gpu

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

// Node pool in the GPU cluster; must match local.gpu_pools in terraform/azure/aks/main.tf.
// AKS-managed GPU: AKS runs a host DCGM exporter (:19400) and the chart runs its own exporter pod (:9400); runs multi-gpu-burn.
const managedPool = "gpumanaged"

// --- Metric definitions ---
//
// A managed GPU pool reports through two scrape paths, and every series comes from exactly one of them
// (aws-observability/helm-charts#387, dcgmExporter.profiling=auto, the default on AKS):
//
//  1. The chart's own dcgm-exporter pod (:9400) on the node. It reports everything except the
//     DCGM_FI_PROF_* (profiling) fields, which it leaves out here because AKS's host exporter already
//     holds the GPU's profiling counters. Its series carry pod attribution.
//  2. AKS's host exporter (:19400), scraped by the chart's dcgm-host job. The agent keeps only its
//     DCGM_FI_PROF_* fields. Its series have no pod attribution and an empty scope version.
//
// exporterMetrics are the metrics of the first path as seen on a Tesla T4 (the same hardware and field
// list as the gpudriver suite, minus profiling). Units and types are the ones CloudWatch reports; a
// metric with no unit has none.
var exporterMetrics = []otelmetrics.MetricDefinition{
	// The six metrics the EKS gpu suite checks.
	{Name: "DCGM_FI_DEV_GPU_UTIL", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "%"},
	{Name: "DCGM_FI_DEV_MEM_COPY_UTIL", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "%"},
	{Name: "DCGM_FI_DEV_FB_USED", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "MiBy"},
	{Name: "DCGM_FI_DEV_GPU_TEMP", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "Cel"},
	{Name: "DCGM_FI_DEV_POWER_USAGE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "W"},
	{Name: "DCGM_FI_DEV_FB_FREE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "MiBy"},
	// derived metrics of the exporter (DCGM_EXP_*): health, clock events and XID errors
	{Name: "DCGM_EXP_CLOCK_EVENTS_COUNT", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1", ExpectedLabels: []string{"clock_event", "window_size_in_ms"}},
	{Name: "DCGM_EXP_GPU_HEALTH_STATUS", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1", ExpectedLabels: []string{"health_watch", "health_error_category", "health_error_code", "health_error_severity"}},
	{Name: "DCGM_EXP_XID_ERRORS_COUNT", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1", ExpectedLabels: []string{"window_size_in_ms"}},
	// power, temperature and memory
	{Name: "DCGM_FI_DEV_BOARD_POWER_LIMIT_ENFORCED_WATTS", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "W"},
	{Name: "DCGM_FI_DEV_BOARD_POWER_LIMIT_REQUESTED_WATTS", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "W"},
	{Name: "DCGM_FI_DEV_FB_TOTAL", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "MiBy"},
	{Name: "DCGM_FI_DEV_FB_USED_PERCENT", MetricType: "gauge", Scope: otelmetrics.ScopePod},
	{Name: "DCGM_FI_DEV_GPU_TEMP_SHUTDOWN_CELSIUS", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "Cel"},
	{Name: "DCGM_FI_DEV_GPU_TEMP_SLOWDOWN_CELSIUS", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "Cel"},
	{Name: "DCGM_FI_DEV_MEMORY_TEMP", MetricType: "gauge", Scope: otelmetrics.ScopePod},
	// clocks and energy
	{Name: "DCGM_FI_DEV_MEM_CLOCK", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "MHz"},
	{Name: "DCGM_FI_DEV_SM_CLOCK", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "MHz"},
	{Name: "DCGM_FI_DEV_TOTAL_ENERGY_CONSUMPTION", MetricType: "counter", Scope: otelmetrics.ScopePod, Unit: "mJ"},
	// clock-event reasons, ECC and page-retirement counters
	{Name: "DCGM_FI_DEV_CLOCKS_EVENT_REASON_HW_POWER_BRAKE_SLOWDOWN_NS", MetricType: "counter", Scope: otelmetrics.ScopePod, Unit: "ns"},
	{Name: "DCGM_FI_DEV_CLOCKS_EVENT_REASON_HW_THERM_SLOWDOWN_NS", MetricType: "counter", Scope: otelmetrics.ScopePod, Unit: "ns"},
	{Name: "DCGM_FI_DEV_CLOCKS_EVENT_REASON_SW_THERM_SLOWDOWN_NS", MetricType: "counter", Scope: otelmetrics.ScopePod, Unit: "ns"},
	{Name: "DCGM_FI_DEV_ECC_DBE_VOL_TOTAL", MetricType: "counter", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_DEV_ECC_SBE_VOL_TOTAL", MetricType: "counter", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_DEV_PAGE_RETIRED_DBE_TOTAL", MetricType: "counter", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_DEV_PAGE_RETIRED_PENDING", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_DEV_PAGE_RETIRED_SBE_TOTAL", MetricType: "counter", Scope: otelmetrics.ScopePod, Unit: "1"},
	// PCIe link and replay
	{Name: "DCGM_FI_DEV_PCIE_LINK_GEN", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_DEV_PCIE_LINK_WIDTH", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_DEV_PCIE_MAX_LINK_GEN", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_DEV_PCIE_MAX_LINK_WIDTH", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_DEV_PCIE_REPLAY_TOTAL", MetricType: "counter", Scope: otelmetrics.ScopePod, Unit: "1"},
}

// hostProfilingMetrics are the profiling fields AKS's host exporter serves, as the chart's dcgm-host
// job keeps them. AKS names two of them differently from this chart's exporter (DRAM_ACTIVE and
// GR_ENGINE_ACTIVE); the chart sets their unit to "1".
var hostProfilingMetrics = []otelmetrics.MetricDefinition{
	{Name: "DCGM_FI_PROF_DRAM_ACTIVE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_PROF_GR_ENGINE_ACTIVE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_PROF_PCIE_RX_BYTES", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "By/s"},
	{Name: "DCGM_FI_PROF_PCIE_TX_BYTES", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "By/s"},
	{Name: "DCGM_FI_PROF_PIPE_TENSOR_ACTIVE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "%"},
}

// exporterOnlyProfilingMetrics are profiling fields this chart's exporter serves when profiling is
// enabled and AKS's host exporter does not serve. On a managed pool (profiling=auto) none may appear.
var exporterOnlyProfilingMetrics = []string{
	"DCGM_FI_PROF_DRAM_UTIL_RATIO",
	"DCGM_FI_PROF_NVLINK_RX_BYTES",
	"DCGM_FI_PROF_NVLINK_TX_BYTES",
	"DCGM_FI_PROF_SM_OCCUPANCY_RATIO",
	"DCGM_FI_PROF_SM_UTIL_RATIO",
}

// managedDCGMMetrics is every metric expected from the managed pool, from both scrape paths.
var managedDCGMMetrics = append(append([]otelmetrics.MetricDefinition{}, exporterMetrics...), hostProfilingMetrics...)

var poolMetrics = map[string][]otelmetrics.MetricDefinition{
	managedPool: managedDCGMMetrics,
}

var managedDCGMMetricNamesList = metricNames(managedDCGMMetrics)

// isHostProfiling reports whether a metric comes from AKS's host exporter rather than the chart's.
func isHostProfiling(name string) bool {
	return strings.HasPrefix(name, "DCGM_FI_PROF_")
}

// Custom labels applied by the Terraform stack.
const (
	podColorLabel  = "k8s.pod.label.ci-test.example.com/pod-color"
	nodeColorLabel = "k8s.node.label.ci-test.example.com/node-color"
)

// --- Helper functions ---

func metricNames(defs []otelmetrics.MetricDefinition) []string {
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

// onPool returns the results whose node belongs to the given AKS node pool
// (AKS node names are aks-<pool>-<id>-vmss<n>). Replaces filterByHostType from test/otel/gpu.
func onPool(results []otelmetrics.MetricResult, pool string) []otelmetrics.MetricResult {
	var out []otelmetrics.MetricResult
	for _, r := range results {
		if strings.HasPrefix(r.Labels.Resource["k8s.node.name"], "aks-"+pool+"-") {
			out = append(out, r)
		}
	}
	return out
}

// poolResults queries a metric and returns its results from one pool, failing if there are none.
func poolResults(t *testing.T, metricName, pool string) []otelmetrics.MetricResult {
	t.Helper()
	results, err := queryCache.Get(context.Background(), metricName)
	require.NoError(t, err, "querying %s", metricName)
	filtered := onPool(results, pool)
	require.NotEmpty(t, filtered, "%s: no results from %s nodes (%d results in the cluster)", metricName, pool, len(results))
	return filtered
}

// forEachPoolMetric runs fn as a parallel subtest <pool>/<metric> for every expected metric of every pool.
func forEachPoolMetric(t *testing.T, fn func(t *testing.T, pool, metricName string, results []otelmetrics.MetricResult)) {
	t.Helper()
	pools := make([]string, 0, len(poolMetrics))
	for p := range poolMetrics {
		pools = append(pools, p)
	}
	sort.Strings(pools)
	for _, pool := range pools {
		for _, metricName := range metricNames(poolMetrics[pool]) {
			pool, metricName := pool, metricName
			t.Run(pool+"/"+metricName, func(t *testing.T) {
				t.Parallel()
				fn(t, pool, metricName, poolResults(t, metricName, pool))
			})
		}
	}
}

// TestDCGMMetricsPresent validates every expected metric arrives from its pool.
func TestDCGMMetricsPresent(t *testing.T) {
	t.Parallel()
	forEachPoolMetric(t, func(*testing.T, string, string, []otelmetrics.MetricResult) {})
}

// logIfIncomplete prints the whole resource of a series that is missing a cloud attribute, with its timestamp
// and datapoint labels, so a failure says which series (which agent pod, which scrape path) lacks the
// detected attributes instead of naming only the first empty one.
func logIfIncomplete(t *testing.T, r otelmetrics.MetricResult) {
	t.Helper()
	res := r.Labels.Resource
	for _, k := range []string{"cloud.provider", "cloud.platform", "cloud.region", "azure.resourcegroup.name", "azure.vm.size", "host.id"} {
		if res[k] == "" {
			t.Logf("series %s at %s has no %s: resource=%v datapoint=%v", r.MetricName, r.Timestamp.UTC().Format(time.RFC3339), k, res, r.Labels.Datapoint)
			return
		}
	}
}
