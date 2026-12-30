//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package gpu_managed

import "github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"

// singleGpuNodePool is the GKE node pool name of this suite's one GPU node.
const singleGpuNodePool = "gpu-managed"

// The gpu_managed cluster has a single GPU node -- no idle/active split like the gpu package.
var clusterHostTypes = []string{singleGpuNodePool}

// DCGM metric definitions (same source names as the device-plugin gpu package).
var dcgmMetrics = []otelmetrics.MetricDefinition{
	{Name: "DCGM_FI_DEV_GPU_UTIL", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "%"},
	{Name: "DCGM_FI_DEV_MEM_COPY_UTIL", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "%"},
	{Name: "DCGM_FI_DEV_FB_USED", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "MiBy"},
	{Name: "DCGM_FI_DEV_GPU_TEMP", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "Cel"},
	{Name: "DCGM_FI_DEV_POWER_USAGE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "W"},
	{Name: "DCGM_FI_DEV_FB_FREE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "MiBy"},
}

// DCGM_FI_PROF_* series come from GKE's own managed exporter, through the chart's gke-managed receiver (this
// chart's exporter leaves them out on GKE in auto mode). GKE's exporter is configured with
// DCGM_EXPORTER_KUBERNETES_GPU_ID_TYPE=device-name, which matches GKE's managed device plugin, so these series
// carry pod attribution. The profiling names are the ones GKE's exporter serves on a T4.
var dcgmProfMetrics = []otelmetrics.MetricDefinition{
	{Name: "DCGM_FI_PROF_SM_ACTIVE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_PROF_GR_ENGINE_ACTIVE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_PROF_PIPE_TENSOR_ACTIVE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
	{Name: "DCGM_FI_PROF_DRAM_ACTIVE", MetricType: "gauge", Scope: otelmetrics.ScopePod, Unit: "1"},
}

func metricNames(defs []otelmetrics.MetricDefinition) []string {
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.Name
	}
	return names
}

var dcgmMetricNamesList = metricNames(dcgmMetrics)

// dcgmAttributedNamesList are the series asserted to carry pod, namespace and container attribution.
// The DCGM_FI_DEV_* series come from this chart's own exporter, whose default GPU id type is uid. GKE's managed
// device plugin hands the kubelet device names (nvidia0), not UUIDs, so on default values those series have no
// pod attribution here. That is a known limit, not something the suite hides: the DEV series are still asserted
// present, non-zero and correctly labelled by the other tests. The profiling series come from GKE's exporter
// and are attributed, so they carry the attribution checks.
var dcgmAttributedNamesList = metricNames(dcgmProfMetrics)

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
// ourselves), so node pool name is what actually distinguishes nodes here, not a GCE machine-type
// string.
const hostTypeAttr = "k8s.node.label.cloud.google.com/gke-nodepool"

// burnPodPrefix is the Deployment that claims this suite's one GPU via GKE's own device plugin.
const burnPodPrefix = "gpu-burn-managed"
