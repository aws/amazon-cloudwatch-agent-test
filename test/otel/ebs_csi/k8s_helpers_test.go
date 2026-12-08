//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package ebs_csi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

type k8sGroundTruth struct {
	pods map[string]corev1.Pod
	// claimVolumes maps the namespace/name of each bound PVC to the EBS volume ID of its PV.
	claimVolumes map[string]string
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
	if groundTruthErr != nil {
		t.Fatalf("failed to build K8s ground truth: %v", groundTruthErr)
	}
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

	podList, err := clientset.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing pods: %w", err)
	}

	pvList, err := clientset.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing persistent volumes: %w", err)
	}

	gt := &k8sGroundTruth{
		pods:         make(map[string]corev1.Pod, len(podList.Items)),
		claimVolumes: make(map[string]string),
	}
	for _, p := range podList.Items {
		p := p
		gt.pods[p.Namespace+"/"+p.Name] = p
	}
	for _, pv := range pvList.Items {
		pv := pv
		if pv.Status.Phase != corev1.VolumeBound || pv.Spec.ClaimRef == nil ||
			pv.Spec.CSI == nil || pv.Spec.CSI.Driver != "ebs.csi.aws.com" {
			continue
		}
		gt.claimVolumes[pv.Spec.ClaimRef.Namespace+"/"+pv.Spec.ClaimRef.Name] = pv.Spec.CSI.VolumeHandle
	}
	return gt, nil
}

// ebsTestVolumeIDs returns the sorted EBS volume IDs of the PVCs that the
// running ebs-test pods mount. It fails the test if a PVC has no bound EBS volume.
func ebsTestVolumeIDs(t *testing.T, gt *k8sGroundTruth) []string {
	t.Helper()
	seen := make(map[string]struct{})
	for _, p := range gt.pods {
		p := p
		if p.Labels["app"] != "ebs-test" || p.Status.Phase != corev1.PodRunning {
			continue
		}
		for _, v := range p.Spec.Volumes {
			v := v
			if v.PersistentVolumeClaim == nil {
				continue
			}
			claim := p.Namespace + "/" + v.PersistentVolumeClaim.ClaimName
			id, ok := gt.claimVolumes[claim]
			require.True(t, ok, "PVC %s of pod %s has no bound EBS CSI volume", claim, p.Name)
			seen[id] = struct{}{}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// imageTagFromPod returns the image tag of the first container of the first
// pod matching the given label selector in the given namespace.
// Returns empty string (and logs via t.Logf) if no matching pod is found.
func imageTagFromPod(t *testing.T, gt *k8sGroundTruth, namespace, labelKey, labelValue string) string {
	t.Helper()
	for _, p := range gt.pods {
		p := p
		if p.Namespace != namespace {
			continue
		}
		if v, ok := p.Labels[labelKey]; ok && v == labelValue {
			if len(p.Spec.Containers) == 0 {
				continue
			}
			image := p.Spec.Containers[0].Image
			if idx := strings.LastIndex(image, ":"); idx != -1 {
				return image[idx+1:]
			}
			return ""
		}
	}
	t.Logf("no pod found with %s=%s in namespace %s", labelKey, labelValue, namespace)
	return ""
}
