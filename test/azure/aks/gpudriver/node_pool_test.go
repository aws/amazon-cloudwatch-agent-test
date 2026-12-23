//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Node pool tests validate what makes these pools "driver-only": AKS installs the NVIDIA driver and
// labels the nodes as NVIDIA accelerators, but runs no host DCGM exporter, so the chart's exporter is the
// only source, and with dcgmExporter.profiling at its default (false) it serves all the profiling fields.

package gpudriver

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// TestDCGMDriverOnlyNodeLabels validates each GPU node is an NVIDIA accelerator node, which is what the
// chart's exporter affinity matches, and carries no kubernetes.azure.com/dcgm-exporter label, which AKS sets
// only on managed-GPU pools. Without that label the chart's dcgm-host job finds no target here.
func TestDCGMDriverOnlyNodeLabels(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	for _, ng := range gpuPools {
		ng := ng
		t.Run(ng.Description+"/"+ng.Pool, func(t *testing.T) {
			nodes := poolNodes(gt, ng.Pool)
			require.Len(t, nodes, 1, "expected one node in pool %s", ng.Pool)
			labels := nodes[0].Labels
			require.Equal(t, "nvidia", labels["kubernetes.azure.com/accelerator"], "%s kubernetes.azure.com/accelerator", ng.Pool)
			_, managed := labels["kubernetes.azure.com/dcgm-exporter"]
			require.False(t, managed, "%s node must not carry kubernetes.azure.com/dcgm-exporter (that is a managed-GPU pool)", ng.Pool)
		})
	}
}

// TestDCGMExporterPodOnEachGPUNode validates the chart's exporter runs, ready, on every GPU node.
func TestDCGMExporterPodOnEachGPUNode(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	for _, ng := range gpuPools {
		ng := ng
		t.Run(ng.Description+"/"+ng.Pool, func(t *testing.T) {
			nodes := poolNodes(gt, ng.Pool)
			require.Len(t, nodes, 1, "expected one node in pool %s", ng.Pool)
			var onNode []corev1.Pod
			for _, p := range gt.pods {
				if p.Namespace == "amazon-cloudwatch" && p.Labels["app.kubernetes.io/component"] == "dcgm-exporter" && p.Spec.NodeName == nodes[0].Name {
					onNode = append(onNode, p)
				}
			}
			require.Len(t, onNode, 1, "expected one dcgm-exporter pod on %s node %s", ng.Pool, nodes[0].Name)
			ready := false
			for _, c := range onNode[0].Status.Conditions {
				if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
					ready = true
				}
			}
			require.True(t, ready, "dcgm-exporter pod %s is not Ready", onNode[0].Name)
		})
	}
}
