//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Package tpu validates the GKE TPU metrics solution of the amazon-cloudwatch-observability chart
// (otelContainerInsights.solutions.tpu) on a GKE cluster with TPU nodes.
//
// terraform/gcp/gke with test_dir=./test/gcp/gke/tpu creates:
//   - a TPU node pool of two nodes (tpu_node_count) labelled cloud.google.com/gke-tpu-accelerator
//   - one tpu-load pod in namespace tpu-workload, which keeps the TPU of one node busy
//   - one idle TPU node, with no workload; it serves only tensorcore_utilization_node and
//     memory_bandwidth_utilization_node
//   - the default pool, whose nodes carry no TPU label
package tpu

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

const (
	// workloadNamespace must match local.tpu_workload_namespaces in terraform/gcp/gke/main.tf.
	workloadNamespace = "tpu-workload"
	tpuNodeLabel      = "cloud.google.com/gke-tpu-accelerator"
)

var (
	env    *environment.MetaData
	cfg    otelmetrics.TestConfig
	client *otelmetrics.OtelMetricsClient

	// busyPod runs in workloadNamespace on busyNode. busyContainer is its container. idleNodes are the TPU
	// nodes without a workload, and otherNodes the nodes without a TPU.
	busyPod, busyContainer, busyNode string
	idleNodes, tpuNodes, otherNodes  []string
)

func TestMain(m *testing.M) {
	environment.RegisterEnvironmentMetaDataFlags()
	flag.Parse()
	env = environment.GetEnvironmentMetaData()

	region := env.Region
	if region == "" {
		region = os.Getenv("AWS_REGION")
	}
	if region == "" {
		fmt.Fprintf(os.Stderr, "Region not set\n")
		os.Exit(1)
	}
	if env.GKEClusterName == "" {
		fmt.Fprintf(os.Stderr, "gkeClusterName flag is required to scope telemetry to this cluster\n")
		os.Exit(1)
	}

	ctx := context.Background()
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		fmt.Fprintf(os.Stderr, "AWS config error: %v\n", err)
		os.Exit(1)
	}
	identity, err := sts.NewFromConfig(awsCfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "STS GetCallerIdentity error: %v\n", err)
		os.Exit(1)
	}

	cfg = otelmetrics.TestConfig{
		Region:         region,
		Endpoint:       fmt.Sprintf("https://monitoring.%s.amazonaws.com", region),
		Timeout:        30 * time.Second,
		MaxRetries:     3,
		ClusterName:    env.GKEClusterName,
		AccountID:      *identity.Account,
		SigningService: "monitoring",
	}
	client, err = otelmetrics.NewClient(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Client error: %v\n", err)
		os.Exit(1)
	}

	if err := findNodesAndPod(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Kubernetes error: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "TPU nodes %v (busy %s, pod %s), idle %v, other %v\n", tpuNodes, busyNode, busyPod, idleNodes, otherNodes)

	os.Exit(m.Run())
}

// findNodesAndPod fills the node and pod variables from the kubeconfig that Terraform writes. It fails unless
// there is one running tpu-load pod on a TPU node and at least one other TPU node.
func findNodesAndPod(ctx context.Context) error {
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = filepath.Join(os.Getenv("HOME"), ".kube", "config")
	}
	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return err
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}

	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	isTPU := map[string]bool{}
	for _, n := range nodes.Items {
		if _, ok := n.Labels[tpuNodeLabel]; ok {
			isTPU[n.Name] = true
			tpuNodes = append(tpuNodes, n.Name)
		} else {
			otherNodes = append(otherNodes, n.Name)
		}
	}

	pod, err := runningPod(ctx, clientset, workloadNamespace)
	if err != nil {
		return err
	}
	if !isTPU[pod.Spec.NodeName] {
		return fmt.Errorf("pod %s/%s runs on %s, which has no %s label", pod.Namespace, pod.Name, pod.Spec.NodeName, tpuNodeLabel)
	}
	busyPod, busyContainer, busyNode = pod.Name, pod.Spec.Containers[0].Name, pod.Spec.NodeName
	for _, n := range tpuNodes {
		if n != busyNode {
			idleNodes = append(idleNodes, n)
		}
	}
	if len(idleNodes) == 0 {
		return fmt.Errorf("no idle TPU node: TPU nodes %v all hold the workload", tpuNodes)
	}
	return nil
}

// runningPod returns the one tpu-load pod of namespace, which must be running.
func runningPod(ctx context.Context, clientset kubernetes.Interface, namespace string) (corev1.Pod, error) {
	list, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=tpu-load"})
	if err != nil {
		return corev1.Pod{}, err
	}
	if len(list.Items) != 1 {
		return corev1.Pod{}, fmt.Errorf("want 1 tpu-load pod in %s, got %d", namespace, len(list.Items))
	}
	pod := list.Items[0]
	if pod.Status.Phase != corev1.PodRunning {
		return corev1.Pod{}, fmt.Errorf("tpu-load pod %s/%s is %s, want Running", namespace, pod.Name, pod.Status.Phase)
	}
	return pod, nil
}
