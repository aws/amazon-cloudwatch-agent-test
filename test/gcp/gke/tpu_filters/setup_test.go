//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Package tpu_filters validates otelFilters on the GKE TPU metrics: the namespaces filter strips the pod
// from the TPU of a filtered namespace without dropping the device series, and the metricNames filter drops
// a TPU metric by exact name.
//
// terraform/gcp/gke with test_dir=./test/gcp/gke/tpu_filters creates (see suite_helm_values there):
//   - 3 TPU nodes: one runs a tpu-load pod in tpu-keep, one a tpu-load pod in tpu-drop, one is idle
//   - otelFilters.namespaces.exclude: ["tpu-drop"]
//   - otelFilters.metricNames.exclude: ["duty_cycle"]
package tpu_filters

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
	keepNamespace = "tpu-keep"
	dropNamespace = "tpu-drop"
	tpuNodeLabel  = "cloud.google.com/gke-tpu-accelerator"
)

var (
	env    *environment.MetaData
	cfg    otelmetrics.TestConfig
	client *otelmetrics.OtelMetricsClient

	// keepPod runs on keepNode and dropPod on dropNode. dropPodUID is the UID of dropPod. idleNode is the TPU
	// node without a workload.
	keepPod, keepContainer, keepNode string
	dropPod, dropPodUID, dropNode    string
	idleNode                         string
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

	if err := findPods(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Kubernetes error: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "keep pod %s on %s, drop pod %s on %s, idle TPU node %s\n", keepPod, keepNode, dropPod, dropNode, idleNode)

	os.Exit(m.Run())
}

// findPods sets the pod and node variables through the kubeconfig that Terraform writes. It fails unless the
// two tpu-load pods run on different TPU nodes and a third TPU node has no workload.
func findPods(ctx context.Context) error {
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

	keep, err := runningPod(ctx, clientset, keepNamespace)
	if err != nil {
		return err
	}
	drop, err := runningPod(ctx, clientset, dropNamespace)
	if err != nil {
		return err
	}
	if keep.Spec.NodeName == drop.Spec.NodeName {
		return fmt.Errorf("tpu-load pods %s and %s share node %s; each needs its own TPU node", keep.Name, drop.Name, keep.Spec.NodeName)
	}
	keepPod, keepContainer, keepNode = keep.Name, keep.Spec.Containers[0].Name, keep.Spec.NodeName
	dropPod, dropPodUID, dropNode = drop.Name, string(drop.UID), drop.Spec.NodeName

	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: tpuNodeLabel})
	if err != nil {
		return err
	}
	for _, n := range nodes.Items {
		if n.Name != keepNode && n.Name != dropNode {
			idleNode = n.Name
		}
	}
	if idleNode == "" {
		return fmt.Errorf("no idle TPU node among %d TPU nodes", len(nodes.Items))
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
