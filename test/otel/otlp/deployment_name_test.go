//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otlp

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/aws/amazon-cloudwatch-agent-test/test/otel/otlpendpoint"
	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

// The short-hash case: a Deployment whose ReplicaSet's pod-template-hash is not 10 characters. The
// hash is the decimal digits of a 32-bit value, so it is 10 characters long for about four
// Deployments in five and shorter for the rest. A k8s.deployment.name derived by stripping only a
// 10-character suffix from the ReplicaSet name would miss this one.
const (
	shortHashDeployment = "otlp-e2e-shorthash"
	shortHashCase       = "shorthash"

	// commonHashLength is the length of most pod-template-hash values; the test needs another length.
	commonHashLength = 10
	// maxHashTries bounds the template changes made to get a hash of another length. Each try has
	// about a one in five chance, so 30 tries all fail with a probability below 0.1%.
	maxHashTries = 30
	// replicaSetTimeout bounds the wait for the Deployment controller to create the ReplicaSet of a
	// template change.
	replicaSetTimeout = time.Minute
	// rolloutTimeout bounds the wait for the sender pod to be available.
	rolloutTimeout = 5 * time.Minute
	// shortHashTelemetryTimeout bounds the wait for the new pod's metrics to reach CloudWatch: the pod
	// starts after the suite's initial propagation wait, and the first records can arrive before the
	// agent's pod cache has the pod (otlpendpoint.PodCacheGrace).
	shortHashTelemetryTimeout = 10 * time.Minute
	pollInterval              = 5 * time.Second

	// hashAnnotation is the pod template annotation changed to get a new pod-template-hash.
	hashAnnotation = "otlp-e2e/hash-try"
)

// shortHashMetrics are the node agent metrics of the sender pod checked for its workload: the OTLP
// counter it sends, and OTel Container Insights metrics from cadvisor and kubeletstats. The node agent
// derives k8s.deployment.name in both its OTLP and its Container Insights pipelines.
var shortHashMetrics = []string{otlpendpoint.MetricName, "container_cpu_usage_seconds_total", "container.memory.working_set"}

// TestDeploymentNameShortHash checks that the node agent sets k8s.deployment.name, k8s.workload.type
// and k8s.workload.name for a Deployment pod whose pod-template-hash is not 10 characters long, on the
// OTLP metrics the pod sends and on its Container Insights metrics. The agent derives the Deployment
// name from the ReplicaSet name and the pod's pod-template-hash label rather than from a ReplicaSet
// informer, so a derivation that assumes the common hash length would fail here.
func TestDeploymentNameShortHash(t *testing.T) {
	ctx := context.Background()
	deployments := kube.AppsV1().Deployments(senderNamespace)

	// The Deployment starts with no replicas, so that the template changes below create ReplicaSets
	// but no pods; it is scaled up once its ReplicaSet has a hash of the needed length.
	_, err := deployments.Create(ctx, shortHashDeploymentSpec(), metav1.CreateOptions{})
	require.NoError(t, err, "create %s", shortHashDeployment)
	t.Cleanup(func() {
		policy := metav1.DeletePropagationForeground
		if err := deployments.Delete(context.Background(), shortHashDeployment,
			metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil {
			t.Logf("delete %s: %v", shortHashDeployment, err)
		}
	})

	rs := newestReplicaSet(t, ctx, 0)
	for try := 1; len(podTemplateHash(rs)) == commonHashLength; try++ {
		require.LessOrEqual(t, try, maxHashTries, "no pod-template-hash of another length than %d after %d template changes",
			commonHashLength, maxHashTries)
		revision := replicaSetRevision(rs)
		patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{%q:%q}}}}}`, hashAnnotation, strconv.Itoa(try))
		_, err := deployments.Patch(ctx, shortHashDeployment, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{})
		require.NoError(t, err, "patch %s", shortHashDeployment)
		rs = newestReplicaSet(t, ctx, revision)
	}
	hash := podTemplateHash(rs)
	t.Logf("ReplicaSet %s, pod-template-hash %q (%d characters)", rs.Name, hash, len(hash))
	require.Equal(t, shortHashDeployment+"-"+hash, rs.Name, "ReplicaSet name")

	_, err = deployments.Patch(ctx, shortHashDeployment, types.StrategicMergePatchType,
		[]byte(`{"spec":{"replicas":1}}`), metav1.PatchOptions{})
	require.NoError(t, err, "scale %s", shortHashDeployment)
	pod := waitForShortHashPod(t, ctx, hash)
	t.Logf("sender pod %s on %s", pod.Name, pod.Spec.NodeName)

	want := map[string]string{
		"k8s.namespace.name":  senderNamespace,
		"k8s.pod.name":        pod.Name,
		"k8s.replicaset.name": rs.Name,
		"k8s.deployment.name": shortHashDeployment,
		"k8s.workload.type":   "Deployment",
		"k8s.workload.name":   shortHashDeployment,
		"service.name":        shortHashDeployment,
	}
	for _, metric := range shortHashMetrics {
		what := fmt.Sprintf("%s of %s", metric, pod.Name)
		labels := map[string]string{"@resource.k8s.pod.name": pod.Name}
		if metric == otlpendpoint.MetricName {
			labels[otlpendpoint.CaseAttribute] = shortHashCase
		}
		results := pollMetric(t, what, metric, labels)
		for _, r := range results {
			for key, value := range want {
				assert.Equal(t, value, r.Labels.Resource[key], "%s: %s", what, key)
			}
			assert.NotContains(t, r.Labels.Resource, "k8s.pod.label.pod-template-hash", what)
			assertNoInternal(t, what, toAny(r.Labels.Resource))
		}
	}
}

// shortHashDeploymentSpec is a sender Deployment like the identity cases in
// terraform/eks/daemon/otel-otlp/main.tf, with no replicas.
func shortHashDeploymentSpec() *appsv1.Deployment {
	replicas := int32(0)
	labels := map[string]string{"app": shortHashDeployment}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: shortHashDeployment, Namespace: senderNamespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    senderContainer,
						Image:   "curlimages/curl:8.8.0",
						Command: []string{"sh", "/sender/sender.sh"},
						Env:     []corev1.EnvVar{{Name: "OTLP_CASE", Value: shortHashCase}},
						Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("10m"),
							corev1.ResourceMemory: resource.MustParse("16Mi"),
						}},
						VolumeMounts: []corev1.VolumeMount{{Name: "sender", MountPath: "/sender"}},
					}},
					Volumes: []corev1.Volume{{
						Name: "sender",
						VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: "otlp-e2e-sender"},
						}},
					}},
				},
			},
		},
	}
}

// newestReplicaSet waits until the Deployment has a ReplicaSet with a revision above after, and
// returns the one with the highest revision.
func newestReplicaSet(t *testing.T, ctx context.Context, after int) *appsv1.ReplicaSet {
	t.Helper()
	deadline := time.Now().Add(replicaSetTimeout)
	for {
		list, err := kube.AppsV1().ReplicaSets(senderNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + shortHashDeployment})
		require.NoError(t, err)
		var newest *appsv1.ReplicaSet
		for i := range list.Items {
			rs := &list.Items[i]
			if !ownedBy(rs.OwnerReferences, "Deployment", shortHashDeployment) {
				continue
			}
			if newest == nil || replicaSetRevision(rs) > replicaSetRevision(newest) {
				newest = rs
			}
		}
		if newest != nil && replicaSetRevision(newest) > after {
			return newest
		}
		if time.Now().After(deadline) {
			names := make([]string, 0, len(list.Items))
			for _, rs := range list.Items {
				names = append(names, fmt.Sprintf("%s (revision %d)", rs.Name, replicaSetRevision(&rs)))
			}
			require.FailNow(t, "no new ReplicaSet", "%s has no ReplicaSet with a revision above %d after %s: %v",
				shortHashDeployment, after, replicaSetTimeout, names)
		}
		time.Sleep(pollInterval)
	}
}

// waitForShortHashPod waits until the Deployment's rollout is done and returns its running pod with
// the pod-template-hash hash. On timeout it logs the Deployment's pods and events.
func waitForShortHashPod(t *testing.T, ctx context.Context, hash string) corev1.Pod {
	t.Helper()
	selector := fmt.Sprintf("app=%s,pod-template-hash=%s", shortHashDeployment, hash)
	deadline := time.Now().Add(rolloutTimeout)
	for {
		d, err := kube.AppsV1().Deployments(senderNamespace).Get(ctx, shortHashDeployment, metav1.GetOptions{})
		require.NoError(t, err)
		pods, err := otlpendpoint.RunningPods(ctx, kube, senderNamespace, selector)
		require.NoError(t, err)
		if d.Status.ObservedGeneration >= d.Generation && d.Status.UpdatedReplicas == 1 &&
			d.Status.AvailableReplicas == 1 && len(pods) == 1 {
			return pods[0]
		}
		if time.Now().After(deadline) {
			logShortHashDiagnostics(t, ctx)
			require.FailNow(t, "rollout timeout", "%s not available after %s: status %+v, %d running pods for %s",
				shortHashDeployment, rolloutTimeout, d.Status, len(pods), selector)
		}
		time.Sleep(pollInterval)
	}
}

func logShortHashDiagnostics(t *testing.T, ctx context.Context) {
	t.Helper()
	pods, err := kube.CoreV1().Pods(senderNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + shortHashDeployment})
	if err != nil {
		t.Logf("list pods: %v", err)
	} else {
		for _, pod := range pods.Items {
			t.Logf("pod %s: phase %s, node %q, conditions %+v, containers %+v",
				pod.Name, pod.Status.Phase, pod.Spec.NodeName, pod.Status.Conditions, pod.Status.ContainerStatuses)
		}
	}
	events, err := kube.CoreV1().Events(senderNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Logf("list events: %v", err)
		return
	}
	for _, e := range events.Items {
		if strings.HasPrefix(e.InvolvedObject.Name, shortHashDeployment) {
			t.Logf("event %s/%s: %s %s", e.InvolvedObject.Kind, e.InvolvedObject.Name, e.Reason, e.Message)
		}
	}
}

// pollMetric queries metric with labels until it returns series or shortHashTelemetryTimeout passes.
func pollMetric(t *testing.T, what, metric string, labels map[string]string) []otelmetrics.MetricResult {
	t.Helper()
	deadline := time.Now().Add(shortHashTelemetryTimeout)
	for {
		results, err := query(metric, labels)
		if err == nil && len(results) > 0 {
			return results
		}
		if time.Now().After(deadline) {
			require.NoError(t, err, "querying %s", what)
			require.FailNow(t, "no metric", "no %s after %s", what, shortHashTelemetryTimeout)
		}
		time.Sleep(retryInterval)
	}
}

func podTemplateHash(rs *appsv1.ReplicaSet) string {
	return rs.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
}

// replicaSetRevision is the Deployment revision the controller records on a ReplicaSet, 0 if absent.
func replicaSetRevision(rs *appsv1.ReplicaSet) int {
	revision, _ := strconv.Atoi(rs.Annotations["deployment.kubernetes.io/revision"])
	return revision
}

func ownedBy(owners []metav1.OwnerReference, kind, name string) bool {
	for _, owner := range owners {
		if owner.Kind == kind && owner.Name == name {
			return true
		}
	}
	return false
}
