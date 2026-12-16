//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package objectscale

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
)

var (
	chartRef    = flag.String("chartRef", "", "helm-charts branch or ref that was installed")
	chartCommit = flag.String("chartCommit", "", "helm-charts commit that was installed")
	kwokNodes   = flag.Int("kwokNodes", 5, "number of kwok nodes the Terraform module created")
	summaryDir  = flag.String("summaryDir", "", "directory to write the run summary JSON to")
	seedObjects = flag.Int("seedObjects", 1000, "objects the seeding-rate measurement creates; 0 skips it")

	clusterName string
	region      string
)

func TestMain(m *testing.M) {
	environment.RegisterEnvironmentMetaDataFlags()
	flag.Parse()
	env := environment.GetEnvironmentMetaData()
	clusterName, region = env.EKSClusterName, env.Region
	if clusterName == "" || region == "" {
		fmt.Fprintln(os.Stderr, "-eksClusterName and -region are required")
		os.Exit(1)
	}
	if err := awsservice.ConfigureAWSClients(region); err != nil {
		fmt.Fprintf(os.Stderr, "configuring AWS clients: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func kubeconfigPath() string {
	if kc := os.Getenv("KUBECONFIG"); kc != "" {
		return kc
	}
	return filepath.Join(os.Getenv("HOME"), ".kube", "config")
}

// restConfig returns the ambient kubeconfig with the given client rate limit.
// client-go defaults to 5 requests per second.
func restConfig(t *testing.T, qps float32, burst int) *rest.Config {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath())
	if err != nil {
		t.Fatalf("building kubeconfig: %v", err)
	}
	cfg.QPS, cfg.Burst = qps, burst
	return cfg
}

func clientset(t *testing.T, qps float32, burst int) *kubernetes.Clientset {
	t.Helper()
	cs, err := kubernetes.NewForConfig(restConfig(t, qps, burst))
	if err != nil {
		t.Fatalf("creating clientset: %v", err)
	}
	return cs
}
