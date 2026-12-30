//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// A deliberately slim suite. What differs when the NVIDIA GPU Operator installs the driver, the toolkit and
// the device plugin is whether the chart's exporter starts, recovers and serves every field, and whether the
// agent maps the GPU to the pod using it. The pipeline checks (attribute scope, dedup, resolution, node
// colour, scope version) behave the same however the driver got there, and run in gpu and gpu_managed.

package gpu_operator

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

// TestDCGMInstrumentationSource validates that all DCGM metrics
// have @instrumentation.@name == "github.com/NVIDIA/dcgm-exporter".
func TestDCGMInstrumentationSource(t *testing.T) {
	t.Parallel()
	for _, metricName := range dcgmMetricNamesList {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (no GPU nodes?)", metricName)
			for _, r := range results {
				name, ok := r.Labels.Instrumentation["@name"]
				require.True(t, ok, "%s missing @instrumentation.@name", metricName)
				require.Equal(t, "github.com/NVIDIA/dcgm-exporter", name, "%s instrumentation name", metricName)
			}
		})
	}
}

// TestGPUOperatorDeviceCount validates the node exposes exactly 1 GPU.
func TestGPUOperatorDeviceCount(t *testing.T) {
	t.Parallel()
	results, err := queryCache.Get(context.Background(), "DCGM_FI_DEV_GPU_UTIL")
	require.NoError(t, err, "querying DCGM_FI_DEV_GPU_UTIL")
	require.NotEmpty(t, results, "DCGM_FI_DEV_GPU_UTIL not available")

	single := filterByHostType(results, singleGpuNodePool)
	require.True(t, len(single) > 0, "No DCGM_FI_DEV_GPU_UTIL results from %s node", singleGpuNodePool)

	gpus := make(map[string]struct{})
	for _, r := range single {
		if g, ok := r.Labels.Datapoint["gpu"]; ok && g != "" {
			gpus[g] = struct{}{}
		}
	}
	require.Equal(t, 1, len(gpus), "Expected 1 GPU on %s, got %d: %v", singleGpuNodePool, len(gpus), gpus)
}

// TestDCGMPodName validates that at least some DCGM results have pod name.
func TestDCGMPodName(t *testing.T) {
	t.Parallel()
	for _, metricName := range dcgmMetricNamesList {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (no GPU nodes?)", metricName)
			var correlated []otelmetrics.MetricResult
			for _, r := range results {
				if _, ok := r.Labels.Resource["k8s.pod.name"]; ok {
					correlated = append(correlated, r)
				}
			}
			require.True(t, len(correlated) > 0,
				"No %s results have @resource.k8s.pod.name — is %s running?", metricName, burnPodPrefix)
			for _, r := range correlated {
				_, hasNS := r.Labels.Resource["k8s.namespace.name"]
				require.True(t, hasNS, "%s correlated result missing @resource.k8s.namespace.name", metricName)
				_, hasNode := r.Labels.Resource["k8s.node.name"]
				require.True(t, hasNode, "%s correlated result missing @resource.k8s.node.name", metricName)
			}
		})
	}
}

// TestDCGMNamespace validates that correlated DCGM results have namespace.
func TestDCGMNamespace(t *testing.T) {
	t.Parallel()
	for _, metricName := range dcgmMetricNamesList {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (no GPU nodes?)", metricName)
			for _, r := range results {
				if _, ok := r.Labels.Resource["k8s.pod.name"]; ok {
					_, hasNS := r.Labels.Resource["k8s.namespace.name"]
					require.True(t, hasNS, "%s correlated result missing namespace", metricName)
				}
			}
		})
	}
}

// TestDCGMActiveNonzero validates the GPU shows non-zero utilization (the burn pod should be
// running). Uses a range query over the last few minutes, not a single instant query: GPU_UTIL from
// a looping burn kernel genuinely reads 0% at some instants between iterations, so a single sample
// can land on zero with the workload still running.
func TestDCGMActiveNonzero(t *testing.T) {
	t.Parallel()
	end := time.Now()
	start := end.Add(-3 * time.Minute)

	escaped := otelmetrics.EscapePromQLValue(cfg.ClusterName)
	promql := fmt.Sprintf(`DCGM_FI_DEV_GPU_UTIL{"@resource.k8s.cluster.name"="%s"}`, escaped)

	results, err := client.QueryRange(context.Background(), promql, start, end, 30*time.Second)
	require.NoError(t, err, "range querying DCGM_FI_DEV_GPU_UTIL")
	require.NotEmpty(t, results, "DCGM_FI_DEV_GPU_UTIL not available (no GPU nodes?)")

	hasNonzero := false
	for _, series := range results {
		for _, v := range series.Values {
			if v > 0 {
				hasNonzero = true
				break
			}
		}
	}
	require.True(t, hasNonzero, "GPU utilization was zero over the last 3 minutes — is %s running?", burnPodPrefix)
}

// TestDCGMDeviceAttributes validates that all DCGM results have the expected
// device datapoint attributes: gpu, UUID, device, modelName, DCGM_FI_DRIVER_VERSION.
func TestDCGMDeviceAttributes(t *testing.T) {
	t.Parallel()
	for _, metricName := range dcgmMetricNamesList {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			t.Parallel()
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (no GPU nodes?)", metricName)
			for _, r := range results {
				gpu, hasGPU := r.Labels.Datapoint["gpu"]
				require.True(t, hasGPU, "%s missing datapoint gpu", metricName)
				require.True(t, gpu != "", "%s has empty datapoint gpu", metricName)

				uuid, hasUUID := r.Labels.Datapoint["UUID"]
				require.True(t, hasUUID, "%s missing datapoint UUID", metricName)
				require.True(t, uuid != "", "%s has empty datapoint UUID", metricName)
				require.True(t, strings.HasPrefix(uuid, "GPU-"),
					"%s UUID should start with 'GPU-', got '%s'", metricName, uuid)

				device, hasDevice := r.Labels.Datapoint["device"]
				require.True(t, hasDevice, "%s missing datapoint device", metricName)
				require.True(t, device != "", "%s has empty datapoint device", metricName)
				require.True(t, strings.HasPrefix(device, "nvidia"),
					"%s device should start with 'nvidia', got '%s'", metricName, device)

				model, hasModel := r.Labels.Datapoint["modelName"]
				require.True(t, hasModel, "%s missing datapoint modelName", metricName)
				require.True(t, model != "", "%s has empty datapoint modelName", metricName)

				// The chart's own exporter serves this suite, and its field list carries the driver version.
				drv, hasDrv := r.Labels.Datapoint["DCGM_FI_DRIVER_VERSION"]
				require.True(t, hasDrv, "%s missing datapoint DCGM_FI_DRIVER_VERSION", metricName)
				require.True(t, drv != "", "%s has empty datapoint DCGM_FI_DRIVER_VERSION", metricName)
			}
		})
	}
}
