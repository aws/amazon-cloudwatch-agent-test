//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Path tests validate the managed-GPU pool: AKS marks the node for host DCGM and labels it as an NVIDIA
// accelerator node, the chart's dcgm-exporter pod runs on it next to AKS's host exporter, every GPU is
// reported once, and each profiling field comes from exactly one of the two.

package gpu

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	agentNamespace     = "amazon-cloudwatch"
	dcgmExporterLabel  = "app.kubernetes.io/component"
	dcgmExporterValue  = "dcgm-exporter"
	managedDCGMLabel   = "kubernetes.azure.com/dcgm-exporter"
	acceleratorLabel   = "kubernetes.azure.com/accelerator"
	agentPoolLabel     = "kubernetes.azure.com/agentpool"
	managedDCGMEnabled = "enabled"
)

type k8sGroundTruth struct {
	nodes []corev1.Node
	pods  []corev1.Pod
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
	return &k8sGroundTruth{nodes: nodes.Items, pods: pods.Items}, nil
}

// poolNode returns the single node of an AKS node pool.
func (gt *k8sGroundTruth) poolNode(t *testing.T, pool string) corev1.Node {
	t.Helper()
	var found []corev1.Node
	for _, n := range gt.nodes {
		if n.Labels[agentPoolLabel] == pool {
			found = append(found, n)
		}
	}
	require.Len(t, found, 1, "expected one node in pool %s", pool)
	return found[0]
}

// dcgmExporterPodsOn returns the chart's dcgm-exporter pods scheduled on the node.
func (gt *k8sGroundTruth) dcgmExporterPodsOn(nodeName string) []corev1.Pod {
	var out []corev1.Pod
	for _, p := range gt.pods {
		if p.Namespace == agentNamespace && p.Labels[dcgmExporterLabel] == dcgmExporterValue && p.Spec.NodeName == nodeName {
			out = append(out, p)
		}
	}
	return out
}

// TestDCGMNodePoolLabels validates AKS marks the managed-GPU node for host DCGM (the label the chart's
// dcgm-host job keeps) and as an NVIDIA accelerator node (the label the chart's exporter affinity matches).
func TestDCGMNodePoolLabels(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	managed := gt.poolNode(t, managedPool)
	require.Equal(t, managedDCGMEnabled, managed.Labels[managedDCGMLabel], "%s node %s label", managedPool, managedDCGMLabel)
	require.Equal(t, "nvidia", managed.Labels[acceleratorLabel], "%s node %s label", managedPool, acceleratorLabel)
}

// TestDCGMExporterPodPlacement validates the chart's exporter pod runs on the managed-GPU node, one pod,
// ready, alongside AKS's host exporter.
func TestDCGMExporterPodPlacement(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	managed := gt.poolNode(t, managedPool)
	pods := gt.dcgmExporterPodsOn(managed.Name)
	require.Len(t, pods, 1, "expected one chart dcgm-exporter pod on managed-GPU node %s", managed.Name)
	ready := false
	for _, c := range pods[0].Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	require.True(t, ready, "dcgm-exporter pod %s on %s is not Ready", pods[0].Name, managed.Name)
}

// TestDCGMNoUnhealthyDCGMServicesCondition validates the managed node does not report
// UnhealthyNvidiaDCGMServices: the chart's exporter running next to AKS's DCGM services must not make AKS
// consider them unhealthy.
func TestDCGMNoUnhealthyDCGMServicesCondition(t *testing.T) {
	t.Parallel()
	gt := getGroundTruth(t)
	managed := gt.poolNode(t, managedPool)
	for _, c := range managed.Status.Conditions {
		if c.Type == "UnhealthyNvidiaDCGMServices" {
			require.Equal(t, corev1.ConditionFalse, c.Status, "node %s condition UnhealthyNvidiaDCGMServices: %s", managed.Name, c.Message)
		}
	}
}

// TestDCGMEachGPUReportedOnce validates every GPU UUID is reported by exactly one node, one GPU on the managed
// pool. DCGM_FI_DEV_GPU_UTIL comes from the chart's exporter only, so this also shows the host exporter's
// copy of the field is not scraped.
func TestDCGMEachGPUReportedOnce(t *testing.T) {
	t.Parallel()
	results, err := queryCache.Get(context.Background(), "DCGM_FI_DEV_GPU_UTIL")
	require.NoError(t, err, "querying DCGM_FI_DEV_GPU_UTIL")
	require.NotEmpty(t, results, "DCGM_FI_DEV_GPU_UTIL not available")

	uuidNodes := make(map[string]map[string]struct{})
	for _, r := range results {
		uuid := r.Labels.Datapoint["UUID"]
		node := r.Labels.Resource["k8s.node.name"]
		require.NotEmpty(t, uuid, "result without UUID on node %q", node)
		if uuidNodes[uuid] == nil {
			uuidNodes[uuid] = make(map[string]struct{})
		}
		uuidNodes[uuid][node] = struct{}{}
	}
	for uuid, nodes := range uuidNodes {
		require.Len(t, nodes, 1, "GPU %s reported by more than one node: %v", uuid, nodes)
	}
	uuids := make(map[string]struct{})
	for _, r := range onPool(results, managedPool) {
		uuids[r.Labels.Datapoint["UUID"]] = struct{}{}
	}
	require.Len(t, uuids, 1, "expected one GPU on %s, got %d", managedPool, len(uuids))
}

// TestDCGMProfilingFromHostOnly validates the profiling fields are reported once, by AKS's host exporter:
// the five it serves have exactly one series per GPU, and the profiling fields only the chart's exporter
// serves (it leaves them out on AKS with dcgmExporter.profiling=auto) are absent.
func TestDCGMProfilingFromHostOnly(t *testing.T) {
	t.Parallel()
	t.Run("host fields have one series per GPU", func(t *testing.T) {
		t.Parallel()
		for _, metricName := range hostProfilingMetricNamesList {
			seen := map[string]int{}
			for _, r := range poolResults(t, metricName, managedPool) {
				seen[r.Labels.Resource["k8s.node.name"]+"/"+r.Labels.Datapoint["UUID"]]++
			}
			for gpuKey, n := range seen {
				require.Equal(t, 1, n, "%s: %d series for GPU %s", metricName, n, gpuKey)
			}
		}
	})
	for _, metricName := range exporterOnlyProfilingMetrics {
		metricName := metricName
		t.Run("absent/"+metricName, func(t *testing.T) {
			t.Parallel()
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.Empty(t, onPool(results, managedPool), "%s must not be reported on a managed pool with profiling=auto", metricName)
		})
	}
}
