//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Node pool tests replace the EKS host.type tests: gpu-burn runs on the managed pool.
//
// The two scrape paths of a managed pool differ in pod attribution:
//   - the chart's exporter pod (:9400) maps GPUs to pods, so the series of the GPU used by multi-gpu-burn
//     carry its pod, container and workload attribution (the EKS correlation checks, as in the gpudriver suite);
//   - AKS's host exporter (:19400) is started without pod mapping, so its profiling series carry none of it,
//     even for the GPU that multi-gpu-burn uses.
package gpu

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

var (
	exporterMetricNamesList      = metricNames(exporterMetrics)
	hostProfilingMetricNamesList = metricNames(hostProfilingMetrics)
)

// burnResults returns the results of a metric that are attributed to a multi-gpu-burn pod.
func burnResults(t *testing.T, metricName string) []otelmetrics.MetricResult {
	t.Helper()
	var out []otelmetrics.MetricResult
	for _, r := range poolResults(t, metricName, managedPool) {
		if strings.HasPrefix(r.Labels.Resource["k8s.pod.name"], "multi-gpu-burn") {
			out = append(out, r)
		}
	}
	require.NotEmpty(t, out, "No %s results from multi-gpu-burn pods on %s", metricName, managedPool)
	return out
}

// TestDCGMExporterPodAttribution validates that the chart's exporter attributes the burned GPU to the
// multi-gpu-burn pod: pod, namespace, container, workload and pod label.
func TestDCGMExporterPodAttribution(t *testing.T) {
	t.Parallel()
	for _, metricName := range exporterMetricNamesList {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			for _, r := range burnResults(t, metricName) {
				res := r.Labels.Resource
				require.Equal(t, "default", res["k8s.namespace.name"], "%s k8s.namespace.name", metricName)
				require.Equal(t, "gpu-burn", res["k8s.container.name"], "%s k8s.container.name", metricName)
				require.Equal(t, "multi-gpu-burn", res["k8s.workload.name"], "%s k8s.workload.name", metricName)
				require.Equal(t, "Deployment", res["k8s.workload.type"], "%s k8s.workload.type", metricName)
				require.Equal(t, "multi-gpu-burn", res["k8s.deployment.name"], "%s k8s.deployment.name", metricName)
				require.Equal(t, "magenta", res[podColorLabel], "%s expected pod-color=magenta", metricName)
				require.NotEmpty(t, res["k8s.node.name"], "%s k8s.node.name", metricName)
			}
		})
	}
}

// TestDCGMExporterHasRawPromotedKeys validates that the raw Prometheus keys (pod, namespace, container)
// are kept at datapoint scope on the burned GPU's exporter series.
func TestDCGMExporterHasRawPromotedKeys(t *testing.T) {
	t.Parallel()
	for _, metricName := range exporterMetricNamesList {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			for _, r := range burnResults(t, metricName) {
				for _, key := range []string{"pod", "namespace", "container"} {
					require.NotEmpty(t, r.Labels.Datapoint[key], "%s datapoint %q", metricName, key)
				}
			}
		})
	}
}

// TestDCGMHostProfilingNoPodAttribution validates that the profiling series from AKS's host exporter
// carry no pod, container or workload attribution, and no raw pod keys at datapoint scope.
func TestDCGMHostProfilingNoPodAttribution(t *testing.T) {
	t.Parallel()
	absentResource := []string{
		"k8s.pod.name", "k8s.namespace.name", "k8s.container.name",
		"k8s.workload.name", "k8s.workload.type", "k8s.deployment.name", podColorLabel,
	}
	absentDatapoint := []string{"pod", "namespace", "container"}
	for _, metricName := range hostProfilingMetricNamesList {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			for _, r := range poolResults(t, metricName, managedPool) {
				for _, attr := range absentResource {
					_, has := r.Labels.Resource[attr]
					require.False(t, has, "%s from the host exporter should not have @resource.%s but got: %s",
						metricName, attr, r.Labels.Resource[attr])
				}
				for _, key := range absentDatapoint {
					_, has := r.Labels.Datapoint[key]
					require.False(t, has, "%s from the host exporter should not have datapoint %q but got: %s",
						metricName, key, r.Labels.Datapoint[key])
				}
			}
		})
	}
}

// TestDCGMManagedActiveNonzero validates that the managed GPU node has non-zero utilization
// (multi-gpu-burn runs on it).
func TestDCGMManagedActiveNonzero(t *testing.T) {
	t.Parallel()
	results, err := queryCache.Get(context.Background(), "DCGM_FI_DEV_GPU_UTIL")
	require.NoError(t, err, "querying DCGM_FI_DEV_GPU_UTIL")
	results = onPool(results, managedPool)
	require.NotEmpty(t, results, "DCGM_FI_DEV_GPU_UTIL not available from %s (no GPU nodes?)", managedPool)

	hasNonzero := false
	for _, r := range results {
		if r.Value > 0 {
			hasNonzero = true
			break
		}
	}
	require.True(t, hasNonzero, "All %s GPU utilization values are zero — is multi-gpu-burn running?", managedPool)
}

// TestDCGMHostProfilingNonzero validates that profiling values from AKS's host exporter are live while
// multi-gpu-burn runs. Profiling is the open question of running two DCGM instances on one node: if the
// exporter and the host service competed for the counters, these would be missing or zero. Graphics-engine
// and DRAM activity are not zero on a GPU that gpu-burn keeps busy. PCIe traffic and tensor activity can
// be, for this workload, so they are only checked for presence in TestDCGMMetricsPresent.
func TestDCGMHostProfilingNonzero(t *testing.T) {
	t.Parallel()
	for _, metricName := range []string{"DCGM_FI_PROF_GR_ENGINE_ACTIVE", "DCGM_FI_PROF_DRAM_ACTIVE"} {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			hasNonzero := false
			for _, r := range poolResults(t, metricName, managedPool) {
				if r.Value > 0 {
					hasNonzero = true
					break
				}
			}
			require.True(t, hasNonzero, "%s is zero on %s while multi-gpu-burn runs", metricName, managedPool)
		})
	}
}
