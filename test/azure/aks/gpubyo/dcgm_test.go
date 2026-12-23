//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package gpubyo

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

// forEachMetric runs fn as a parallel subtest per expected metric, with the metric's results from the BYO
// pool. It fails the subtest when the metric is missing.
func forEachMetric(t *testing.T, fn func(t *testing.T, md otelmetrics.MetricDefinition, results []otelmetrics.MetricResult)) {
	t.Helper()
	for _, md := range dcgmMetrics {
		md := md
		t.Run(md.Name, func(t *testing.T) {
			t.Parallel()
			results, err := queryCache.Get(context.Background(), md.Name)
			require.NoError(t, err, "querying %s", md.Name)
			var onPool []otelmetrics.MetricResult
			for _, r := range results {
				if strings.HasPrefix(r.Labels.Resource["k8s.node.name"], "aks-"+byoPool+"-") {
					onPool = append(onPool, r)
				}
			}
			require.NotEmpty(t, onPool, "%s: no results from %s nodes (%d results in the cluster)", md.Name, byoPool, len(results))
			fn(t, md, onPool)
		})
	}
}

// burnResults returns the results attributed to a multi-gpu-burn pod.
func burnResults(results []otelmetrics.MetricResult) []otelmetrics.MetricResult {
	var out []otelmetrics.MetricResult
	for _, r := range results {
		if strings.HasPrefix(r.Labels.Resource["k8s.pod.name"], "multi-gpu-burn") {
			out = append(out, r)
		}
	}
	return out
}

// TestDCGMMetricsPresent validates every metric of the chart's exporter arrives from the BYO pool, the
// eight profiling fields included. The chart's exporter holds the profiling counters here: nothing else on
// the node runs DCGM, and dcgmExporter.profiling is false (the default).
func TestDCGMMetricsPresent(t *testing.T) {
	t.Parallel()
	forEachMetric(t, func(*testing.T, otelmetrics.MetricDefinition, []otelmetrics.MetricResult) {})
}

// TestDCGMScrapePath validates every series came through the chart's exporter pod (:9400) and none through
// the host-exporter job (dcgm-host, :19400), which finds no target on a node without AKS's host exporter.
func TestDCGMScrapePath(t *testing.T) {
	t.Parallel()
	forEachMetric(t, func(t *testing.T, md otelmetrics.MetricDefinition, results []otelmetrics.MetricResult) {
		for _, r := range results {
			require.Equal(t, "9400", r.Labels.Resource["server.port"], "%s server.port", md.Name)
			require.NotEqual(t, "dcgm-host", r.Labels.Resource["service.name"], "%s service.name", md.Name)
			require.Equal(t, "dcgm", r.Labels.Instrumentation["cloudwatch.pipeline"], "%s cloudwatch.pipeline", md.Name)
		}
	})
}

// TestDCGMDeviceAndIdentityAttributes validates the per-GPU datapoint attributes, the azure.aks resource
// attributes, the scope and the host identity, the same as the other GPU suites check.
func TestDCGMDeviceAndIdentityAttributes(t *testing.T) {
	t.Parallel()
	forEachMetric(t, func(t *testing.T, md otelmetrics.MetricDefinition, results []otelmetrics.MetricResult) {
		for _, r := range results {
			dp, res, scope := r.Labels.Datapoint, r.Labels.Resource, r.Labels.Instrumentation
			require.NotEmpty(t, dp["gpu"], "%s datapoint gpu", md.Name)
			require.True(t, strings.HasPrefix(dp["UUID"], "GPU-"), "%s UUID should start with GPU-, got %q", md.Name, dp["UUID"])
			require.True(t, strings.HasPrefix(dp["device"], "nvidia"), "%s device should start with nvidia, got %q", md.Name, dp["device"])
			require.NotEmpty(t, dp["modelName"], "%s datapoint modelName", md.Name)
			require.NotEmpty(t, dp["DCGM_FI_DRIVER_VERSION"], "%s datapoint DCGM_FI_DRIVER_VERSION", md.Name)
			for _, key := range []string{"Hostname", "pci_bus_id"} {
				_, has := dp[key]
				require.False(t, has, "%s datapoint %s should be removed", md.Name, key)
			}

			logIfIncomplete(t, r)
			require.Equal(t, "azure", res["cloud.provider"], "%s cloud.provider", md.Name)
			require.Equal(t, "azure.aks", res["cloud.platform"], "%s cloud.platform", md.Name)
			require.Equal(t, env.AKSClusterName, res["k8s.cluster.name"], "%s k8s.cluster.name", md.Name)
			require.Equal(t, env.AzureLocation, res["cloud.region"], "%s cloud.region", md.Name)
			require.Equal(t, env.AzureResourceGroup, res["azure.resourcegroup.name"], "%s azure.resourcegroup.name", md.Name)
			require.Equal(t, env.AzureVMSize, res["azure.vm.size"], "%s azure.vm.size", md.Name)
			require.NotEmpty(t, res["host.id"], "%s host.id", md.Name)
			require.Equal(t, res["k8s.node.name"], res["host.name"], "%s host.name should equal k8s.node.name", md.Name)
			require.Equal(t, "green", res["k8s.node.label.ci-test.example.com/node-color"], "%s node color", md.Name)
			for _, attr := range []string{"hw.type", "hw.vendor", "hw.model", "hw.name", "hw.id"} {
				_, has := res[attr]
				require.False(t, has, "%s unexpected @resource.%s", md.Name, attr)
			}

			require.Equal(t, "github.com/NVIDIA/dcgm-exporter", scope["@name"], "%s @instrumentation.@name", md.Name)
			require.NotEmpty(t, scope["@version"], "%s @instrumentation.@version", md.Name)
			require.Equal(t, "cloudwatch-agent", scope["cloudwatch.source"], "%s cloudwatch.source", md.Name)
			require.Equal(t, "k8s-otel-container-insights", scope["cloudwatch.solution"], "%s cloudwatch.solution", md.Name)
		}
	})
}

// TestDCGMPodAttribution validates the exporter maps the burned GPU to the multi-gpu-burn pod, which also
// shows the pod-resources access works for a GPU that the GPU Operator's device plugin allocated.
func TestDCGMPodAttribution(t *testing.T) {
	t.Parallel()
	forEachMetric(t, func(t *testing.T, md otelmetrics.MetricDefinition, results []otelmetrics.MetricResult) {
		burn := burnResults(results)
		require.NotEmpty(t, burn, "No %s results from multi-gpu-burn pods", md.Name)
		for _, r := range burn {
			res := r.Labels.Resource
			require.Equal(t, "default", res["k8s.namespace.name"], "%s k8s.namespace.name", md.Name)
			require.Equal(t, "gpu-burn", res["k8s.container.name"], "%s k8s.container.name", md.Name)
			require.Equal(t, "multi-gpu-burn", res["k8s.workload.name"], "%s k8s.workload.name", md.Name)
			require.Equal(t, "Deployment", res["k8s.workload.type"], "%s k8s.workload.type", md.Name)
			require.Equal(t, "multi-gpu-burn", res["k8s.deployment.name"], "%s k8s.deployment.name", md.Name)
			require.Equal(t, "magenta", res[podColorLabel], "%s expected pod-color=magenta", md.Name)
			for _, key := range []string{"pod", "namespace", "container"} {
				require.NotEmpty(t, r.Labels.Datapoint[key], "%s datapoint %q", md.Name, key)
			}
		}
	})
}

// TestDCGMUnitsAndTypes validates each metric's unit (when one is defined) and type.
func TestDCGMUnitsAndTypes(t *testing.T) {
	t.Parallel()
	typeLabel := map[string]string{"gauge": "Gauge", "counter": "Sum"}
	forEachMetric(t, func(t *testing.T, md otelmetrics.MetricDefinition, results []otelmetrics.MetricResult) {
		want, known := typeLabel[md.MetricType]
		require.True(t, known, "%s: no __type__ mapping for metric type %q", md.Name, md.MetricType)
		for _, r := range results {
			if md.Unit != "" {
				require.Equal(t, md.Unit, r.Labels.Datapoint["__unit__"], "%s unit", md.Name)
			}
			require.Equal(t, want, r.Labels.Datapoint["__type__"], "%s type", md.Name)
		}
	})
}

// TestDCGMDeprecatedAttributesAndRawLabels validates the dcgm pipeline removed the deprecated semantic
// convention attributes and left the raw Prometheus labels at datapoint scope only.
func TestDCGMDeprecatedAttributesAndRawLabels(t *testing.T) {
	t.Parallel()
	forEachMetric(t, func(t *testing.T, md otelmetrics.MetricDefinition, results []otelmetrics.MetricResult) {
		require.NoError(t, otelmetrics.CheckDeprecatedSemconvRemoved(md.Name, results))
		require.NoError(t, otelmetrics.CheckRawLabelsNotAtResourceScope(md.Name, results, []string{"pod", "namespace", "container"}))
	})
}

// TestDCGMScopeVersionMatchesImage validates the scope version equals the exporter pod's image tag, which
// catches drift between the image the chart runs and what the agent reports.
func TestDCGMScopeVersionMatchesImage(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	pods := gt.exporterPodsOn(gt.byoNode(t).Name)
	require.Len(t, pods, 1, "expected one dcgm-exporter pod")
	image := pods[0].Spec.Containers[0].Image
	tag := image[strings.LastIndex(image, ":")+1:]
	results, err := queryCache.Get(context.Background(), "DCGM_FI_DEV_GPU_UTIL")
	require.NoError(t, err, "querying DCGM_FI_DEV_GPU_UTIL")
	require.NotEmpty(t, results, "DCGM_FI_DEV_GPU_UTIL not available")
	require.Equal(t, tag, results[0].Labels.Instrumentation["@version"], "scope version should equal the exporter image tag (image %s)", image)
}

// TestDCGMActiveNonzero validates the GPU is busy: gpu-burn runs on it, and nonzero utilisation shows the
// metrics are live and not just present.
func TestDCGMActiveNonzero(t *testing.T) {
	t.Parallel()
	results, err := queryCache.Get(context.Background(), "DCGM_FI_DEV_GPU_UTIL")
	require.NoError(t, err, "querying DCGM_FI_DEV_GPU_UTIL")
	require.NotEmpty(t, results, "DCGM_FI_DEV_GPU_UTIL not available")
	for _, r := range results {
		if r.Value > 0 {
			return
		}
	}
	require.Fail(t, "All GPU utilization values are zero — is multi-gpu-burn running?")
}

// TestDCGMProfilingNonzero validates the profiling values are live. They are the fields that fail when a
// second DCGM instance holds the counters, so a zero here while the GPU is busy would be a regression.
func TestDCGMProfilingNonzero(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"DCGM_FI_PROF_SM_UTIL_RATIO", "DCGM_FI_PROF_SM_OCCUPANCY_RATIO", "DCGM_FI_PROF_DRAM_UTIL_RATIO"} {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			results, err := queryCache.Get(context.Background(), name)
			require.NoError(t, err, "querying %s", name)
			require.NotEmpty(t, results, "%s not available", name)
			for _, r := range results {
				if r.Value > 0 {
					return
				}
			}
			require.Fail(t, fmt.Sprintf("%s is zero while multi-gpu-burn runs", name))
		})
	}
}

// TestDCGMNoDuplicateSeries validates one series per (node, GPU UUID).
func TestDCGMNoDuplicateSeries(t *testing.T) {
	t.Parallel()
	results, err := queryCache.Get(context.Background(), "DCGM_FI_DEV_GPU_UTIL")
	require.NoError(t, err, "querying DCGM_FI_DEV_GPU_UTIL")
	require.NotEmpty(t, results, "DCGM_FI_DEV_GPU_UTIL not available")
	node, uuid := results[0].Labels.Resource["k8s.node.name"], results[0].Labels.Datapoint["UUID"]
	require.NotEmpty(t, uuid, "result on %s without UUID", node)
	promql := fmt.Sprintf(`DCGM_FI_DEV_GPU_UTIL{"@resource.k8s.cluster.name"="%s","@resource.k8s.node.name"="%s",UUID="%s"}`,
		otelmetrics.EscapePromQLValue(cfg.ClusterName), otelmetrics.EscapePromQLValue(node), otelmetrics.EscapePromQLValue(uuid))
	pinned, err := client.Query(context.Background(), promql)
	require.NoError(t, err, "querying pinned DCGM_FI_DEV_GPU_UTIL")
	require.Len(t, pinned, 1, "expected exactly 1 series for DCGM_FI_DEV_GPU_UTIL{node=%s,UUID=%s}", node, uuid)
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
