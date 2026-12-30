//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package gpu

import "github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"

// GKE node pool names in the GPU cluster.
var clusterHostTypes = []string{"gpu-single", "gpu-multi"}

// --- Metric definitions ---

var nodeExporterMetrics = []otelmetrics.MetricDefinition{
	{Name: "node_cpu_seconds_total", MetricType: "counter", Scope: otelmetrics.ScopeNode, ExpectedLabels: []string{"cpu", "mode"}, Unit: "s"},
	{Name: "node_memory_MemAvailable_bytes", MetricType: "gauge", Scope: otelmetrics.ScopeNode, Unit: "By"},
	{Name: "node_filesystem_avail_bytes", MetricType: "gauge", Scope: otelmetrics.ScopeNode, ExpectedLabels: []string{"device", "mountpoint", "fstype"}, Unit: "By"},
	{Name: "node_network_receive_bytes_total", MetricType: "counter", Scope: otelmetrics.ScopeNode, ExpectedLabels: []string{"device"}, Unit: "By"},
	{Name: "node_load1", MetricType: "gauge", Scope: otelmetrics.ScopeNode},
}

var cadvisorMetrics = []otelmetrics.MetricDefinition{
	{Name: "container_cpu_usage_seconds_total", MetricType: "counter", Scope: otelmetrics.ScopeContainer, ExpectedLabels: []string{"cpu"}, Unit: "s"},
	{Name: "container_memory_working_set_bytes", MetricType: "gauge", Scope: otelmetrics.ScopeContainer, Unit: "By"},
	{Name: "container_memory_usage_bytes", MetricType: "gauge", Scope: otelmetrics.ScopeContainer, Unit: "By"},
	{Name: "container_network_receive_bytes_total", MetricType: "counter", Scope: otelmetrics.ScopePod, ExpectedLabels: []string{"interface"}, Unit: "By"},
}

var kubeletstatsNodeMetrics = []otelmetrics.MetricDefinition{
	{Name: "k8s.node.cpu.usage", MetricType: "gauge", Scope: otelmetrics.ScopeNode, Unit: "{cpu}"},
	{Name: "k8s.node.memory.working_set", MetricType: "gauge", Scope: otelmetrics.ScopeNode, Unit: "By"},
	{Name: "k8s.node.filesystem.available", MetricType: "gauge", Scope: otelmetrics.ScopeNode, Unit: "By"},
	{Name: "k8s.node.network.io", MetricType: "counter", Scope: otelmetrics.ScopeNode, ExpectedLabels: []string{"interface", "direction"}, Unit: "By"},
}

var kubeletstatsPodMetrics = []otelmetrics.MetricDefinition{
	{Name: "k8s.pod.cpu.usage", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "{cpu}"},
	{Name: "k8s.pod.memory.working_set", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "By"},
	{Name: "k8s.pod.network.io", MetricType: "counter", Scope: otelmetrics.ScopePod, ExpectedLabels: []string{"interface", "direction"}, Unit: "By"},
}

var kubeletstatsContainerMetrics = []otelmetrics.MetricDefinition{
	{Name: "container.cpu.usage", MetricType: "gauge", Scope: otelmetrics.ScopeContainer, Unit: "{cpu}"},
	{Name: "container.memory.working_set", MetricType: "gauge", Scope: otelmetrics.ScopeContainer, Unit: "By"},
	{Name: "container.memory.usage", MetricType: "gauge", Scope: otelmetrics.ScopeContainer, Unit: "By"},
}

var kubeletstatsMetrics = func() []otelmetrics.MetricDefinition {
	var all []otelmetrics.MetricDefinition
	all = append(all, kubeletstatsNodeMetrics...)
	all = append(all, kubeletstatsPodMetrics...)
	all = append(all, kubeletstatsContainerMetrics...)
	return all
}()

var dcgmMetrics = []otelmetrics.MetricDefinition{
	{Name: "DCGM_FI_DEV_GPU_UTIL", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "%"},
	{Name: "DCGM_FI_DEV_MEM_COPY_UTIL", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "%"},
	{Name: "DCGM_FI_DEV_FB_USED", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "MiBy"},
	{Name: "DCGM_FI_DEV_GPU_TEMP", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "Cel"},
	{Name: "DCGM_FI_DEV_POWER_USAGE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "W"},
	{Name: "DCGM_FI_DEV_FB_FREE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "MiBy"},
}

// --- Helper functions ---

func metricNames(defs []otelmetrics.MetricDefinition) []string {
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

// Custom pod label constant.
const podColorLabel = "k8s.pod.label.ci-test.example.com/pod-color"

// hostTypeAttr is used instead of the semconv host.type resource attribute: as of this writing, the
// latest released amazon-cloudwatch-agent image does not implement GKE host.type detection, even
// with it explicitly enabled in the collector config and with correct IAM/OAuth scope (confirmed
// directly on throwaway debug clusters -- the real agent logs zero trace for host.type, success or
// failure, while a vanilla otelcol-contrib build given the identical config/scope resolves it
// cleanly). Traced to the exact cause: amazon-cloudwatch-agent vendors its own fork of
// resourcedetectionprocessor, and the released v1.300075.0 pins that fork at a commit predating GKE
// host.type support (added upstream 2026-09-03). The fork's main branch has since picked up that
// support (commit acb9650ceb97, 2026-12-02), so it's expected in whatever release ships next -- not
// an architectural GKE gap, just a release lag. Worth re-checking once that release is out.
// cloud.google.com/gke-nodepool is set automatically by GKE itself
// on every node (confirmed reliably populated, unlike a custom label we'd have to maintain
// ourselves -- and did once get wrong, see gke_gpu_single_machine_type's own comment), so node pool
// name (gpu-single/gpu-multi/gpu-managed) is what actually distinguishes nodes here, not a GCE
// machine-type string.
const hostTypeAttr = "k8s.node.label.cloud.google.com/gke-nodepool"

// gpuNodePools lists the GKE node pools with NVIDIA GPUs in this cluster.
var gpuNodePools = []struct {
	NodePool    string
	Description string
}{
	{"gpu-single", "GPU-single"},
	{"gpu-multi", "GPU-multi"},
}
