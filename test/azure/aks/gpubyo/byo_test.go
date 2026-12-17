//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// BYO tests validate the part of the scenario that is not about metrics: what the exporter does before a
// driver exists, and that it starts by itself once the NVIDIA GPU Operator has provided one.
// terraform/azure/aks records the first in the ConfigMap byo-baseline and the second in byo-recovery, because
// the pre-driver state is gone by the time these tests run.

package gpubyo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	agentNamespace    = "amazon-cloudwatch"
	agentPoolLabel    = "kubernetes.azure.com/agentpool"
	dcgmExporterLabel = "app.kubernetes.io/component"
	dcgmExporterValue = "dcgm-exporter"
	cdiAnnotation     = "nvidia.cdi.k8s.io/container.dcgm-exporter"
	cdiAnnotationVal  = "management.nvidia.com/gpu=all"
)

type k8sGroundTruth struct {
	nodes    []corev1.Node
	pods     []corev1.Pod
	baseline map[string]string
	recovery map[string]string
}

var (
	groundTruth     *k8sGroundTruth
	groundTruthOnce sync.Once
	groundTruthErr  error
)

func getGroundTruth(t *testing.T) *k8sGroundTruth {
	t.Helper()
	groundTruthOnce.Do(func() {
		groundTruth, groundTruthErr = buildGroundTruth()
	})
	require.NoError(t, groundTruthErr, "building K8s ground truth")
	return groundTruth
}

func buildGroundTruth() (*k8sGroundTruth, error) {
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = filepath.Join(os.Getenv("HOME"), ".kube", "config")
	}
	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("building kubeconfig: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("creating K8s clientset: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	pods, err := clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing pods: %w", err)
	}
	gt := &k8sGroundTruth{nodes: nodes.Items, pods: pods.Items}
	for name, dst := range map[string]*map[string]string{"byo-baseline": &gt.baseline, "byo-recovery": &gt.recovery} {
		cm, err := clientset.CoreV1().ConfigMaps(agentNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("reading ConfigMap %s/%s (written by the Terraform stack): %w", agentNamespace, name, err)
		}
		*dst = cm.Data
	}
	return gt, nil
}

// byoNode returns the single node of the BYO pool.
func (gt *k8sGroundTruth) byoNode(t *testing.T) corev1.Node {
	t.Helper()
	var found []corev1.Node
	for _, n := range gt.nodes {
		if n.Labels[agentPoolLabel] == byoPool {
			found = append(found, n)
		}
	}
	require.Len(t, found, 1, "expected one node in pool %s", byoPool)
	return found[0]
}

// exporterPodsOn returns the chart's dcgm-exporter pods on the node.
func (gt *k8sGroundTruth) exporterPodsOn(nodeName string) []corev1.Pod {
	var out []corev1.Pod
	for _, p := range gt.pods {
		if p.Namespace == agentNamespace && p.Labels[dcgmExporterLabel] == dcgmExporterValue && p.Spec.NodeName == nodeName {
			out = append(out, p)
		}
	}
	return out
}

// TestBYONodeShape validates the pool is a bring-your-own-driver pool that the operator has since equipped:
// an NVIDIA accelerator node with no AKS host DCGM exporter, which now advertises the GPU. A device that is
// advertised here can only have come from the GPU Operator, because AKS installed neither driver nor plugin.
func TestBYONodeShape(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	node := gt.byoNode(t)
	require.Equal(t, "nvidia", node.Labels["kubernetes.azure.com/accelerator"], "node label kubernetes.azure.com/accelerator")
	_, managed := node.Labels["kubernetes.azure.com/dcgm-exporter"]
	require.False(t, managed, "a BYO node must not carry kubernetes.azure.com/dcgm-exporter (that is a managed-GPU pool)")
	gpus := node.Status.Allocatable["nvidia.com/gpu"]
	require.Equal(t, int64(1), gpus.Value(), "allocatable nvidia.com/gpu on %s", node.Name)
}

// TestBYOExporterFailedBeforeDriver validates what the exporter did before any driver existed: the pod
// was created on the node, could not become ready, restarted, and logged why.
func TestBYOExporterFailedBeforeDriver(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	b := gt.baseline
	require.NotEmpty(t, b["pod-name"], "the exporter pod was not created before the driver was installed")
	require.Contains(t, b["log-line"], "ERROR_LIBRARY_NOT_FOUND", "the exporter log before the driver was installed")
	require.Contains(t, b["log-line"], "libnvidia-ml", "the exporter log before the driver was installed")
	restarts, err := strconv.Atoi(b["restart-count"])
	require.NoError(t, err, "restart-count %q", b["restart-count"])
	require.GreaterOrEqual(t, restarts, 1, "the exporter should have restarted at least once before the driver existed")
	require.NotEqual(t, "true", b["ready"], "the exporter must not be Ready before the driver is installed")
}

// TestBYOExporterRecovered validates the same pod that failed is the one serving now: it was not deleted,
// patched or replaced, it started by itself after the GPU Operator's toolkit came up, and it is Ready.
func TestBYOExporterRecovered(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	node := gt.byoNode(t)
	pods := gt.exporterPodsOn(node.Name)
	require.Len(t, pods, 1, "expected one dcgm-exporter pod on %s", node.Name)
	pod := pods[0]
	require.Equal(t, gt.baseline["pod-name"], pod.Name, "the pod that failed before the driver must be the one that recovered")
	require.Equal(t, gt.baseline["pod-name"], gt.recovery["pod-name"], "byo-recovery pod")
	ready := false
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	require.True(t, ready, "dcgm-exporter pod %s is not Ready", pod.Name)
	seconds, err := strconv.Atoi(gt.recovery["seconds"])
	require.NoError(t, err, "recovery seconds %q", gt.recovery["seconds"])
	t.Logf("exporter pod %s recovered %d s after the GPU Operator was installed", pod.Name, seconds)
	require.Less(t, seconds, 15*60, "recovery took longer than the 15 minutes the stack allows")
}

// TestBYOExporterAnnotation validates the pod carries the annotation the NRI plugin needs to inject the
// driver libraries. Without it the pod keeps failing even with a healthy GPU Operator.
func TestBYOExporterAnnotation(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	pods := gt.exporterPodsOn(gt.byoNode(t).Name)
	require.Len(t, pods, 1, "expected one dcgm-exporter pod")
	require.Equal(t, cdiAnnotationVal, pods[0].Annotations[cdiAnnotation], "pod annotation %s", cdiAnnotation)
}
