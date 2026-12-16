// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package objectscale

import (
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func node(name string, labels map[string]string) corev1.Node {
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

func clusterNodes() []corev1.Node {
	return []corev1.Node{
		node("a", map[string]string{perfRoleLabel: roleMeasured}),
		node("b", map[string]string{perfRoleLabel: roleAgents}),
		node("c", map[string]string{perfRoleLabel: roleTools}),
		node("kwok-1", map[string]string{kwokTypeLabel: kwokTypeValue}),
		node("kwok-0", map[string]string{kwokTypeLabel: kwokTypeValue}),
	}
}

func TestClassifyNodes(t *testing.T) {
	c, err := ClassifyNodes(clusterNodes())
	if err != nil {
		t.Fatal(err)
	}
	if c.Measured != "a" || c.Agents != "b" || c.Tools != "c" || c.Real != 3 ||
		strings.Join(c.Kwok, ",") != "kwok-0,kwok-1" {
		t.Errorf("ClassifyNodes = %+v", c)
	}
	missing := clusterNodes()[1:]
	if _, err := ClassifyNodes(missing); err == nil || !strings.Contains(err.Error(), "perf-role=measured") {
		t.Errorf("no measured node: error %v", err)
	}
	two := append(clusterNodes(), node("b2", map[string]string{perfRoleLabel: roleAgents}))
	if _, err := ClassifyNodes(two); err == nil {
		t.Error("two agents nodes: want error")
	}
}

func TestReadyKwokNodes(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	nodes := clusterNodes()
	ready := func(n *corev1.Node, since time.Duration) {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(now.Add(-since))}}
	}
	ready(&nodes[0], time.Hour) // real node: ignored
	ready(&nodes[3], 2*time.Minute)
	ready(&nodes[4], 10*time.Second)
	if got := ReadyKwokNodes(nodes, now, time.Minute); strings.Join(got, ",") != "kwok-1" {
		t.Errorf("ReadyKwokNodes = %v, want [kwok-1]", got)
	}
}

func pod(namespace, name, nodeName, ownerKind, ownerName, hash string) corev1.Pod {
	yes := true
	p := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{}},
		Spec:       corev1.PodSpec{NodeName: nodeName},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if ownerKind != "" {
		p.OwnerReferences = []metav1.OwnerReference{{Kind: ownerKind, Name: ownerName, Controller: &yes}}
	}
	if hash != "" {
		p.Labels["pod-template-hash"] = hash
	}
	return p
}

func TestPodOwner(t *testing.T) {
	for _, tc := range []struct {
		pod        corev1.Pod
		kind, name string
	}{
		{pod("ns", "p", "a", "DaemonSet", "cloudwatch-agent", ""), "DaemonSet", "cloudwatch-agent"},
		{pod("ns", "p", "a", "ReplicaSet", "kube-state-metrics-5d9f", "5d9f"), "Deployment", "kube-state-metrics"},
		{pod("ns", "p", "a", "ReplicaSet", "standalone-rs", ""), "ReplicaSet", "standalone-rs"},
		{pod("ns", "p", "a", "Job", "j", ""), "Job", "j"},
		{pod("ns", "p", "a", "", "", ""), "", ""},
	} {
		if kind, name := PodOwner(tc.pod); kind != tc.kind || name != tc.name {
			t.Errorf("PodOwner(%v) = %s %s, want %s %s", tc.pod.OwnerReferences, kind, name, tc.kind, tc.name)
		}
	}
}

func TestChartPodsOnKwokNodes(t *testing.T) {
	pods := []corev1.Pod{
		pod(ChartNamespace, "agent-x", "kwok-0", "DaemonSet", "cloudwatch-agent", ""),
		pod(ChartNamespace, "agent-a", "a", "DaemonSet", "cloudwatch-agent", ""),
		pod("kube-system", "aws-node-y", "kwok-0", "DaemonSet", "aws-node", ""),
	}
	got := ChartPodsOnKwokNodes(pods, []string{"kwok-0"})
	if len(got) != 1 || !strings.Contains(got[0], "agent-x (DaemonSet cloudwatch-agent) on kwok node kwok-0") {
		t.Errorf("ChartPodsOnKwokNodes = %q", got)
	}
}

func TestDaemonSetsTargetingKwokNodes(t *testing.T) {
	ds := func(ns, name string, desired int32) appsv1.DaemonSet {
		return appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: desired}}
	}
	got := DaemonSetsTargetingKwokNodes([]appsv1.DaemonSet{
		ds(ChartNamespace, "cloudwatch-agent", 8),
		ds(ChartNamespace, "node-exporter", 3),
		ds(ChartNamespace, "dcgm-exporter", 0),
		ds("kube-system", "aws-node", 8),
	}, 3)
	if len(got) != 1 || !strings.Contains(got[0], "cloudwatch-agent wants 8 pods on a cluster with 3 real nodes") {
		t.Errorf("DaemonSetsTargetingKwokNodes = %q", got)
	}
}

func TestDisallowedPods(t *testing.T) {
	nodes, err := ClassifyNodes(clusterNodes())
	if err != nil {
		t.Fatal(err)
	}
	done := pod("default", "finished-job", "a", "Job", "j", "")
	done.Status.Phase = corev1.PodSucceeded
	pods := []corev1.Pod{
		// Allowed on both nodes.
		pod("kube-system", "aws-node-a", "a", "DaemonSet", "aws-node", ""),
		pod(ChartNamespace, "cloudwatch-agent-a", "a", "DaemonSet", "cloudwatch-agent", ""),
		pod(ChartNamespace, "node-exporter-b", "b", "DaemonSet", "node-exporter", ""),
		// Allowed on the agents node only.
		pod(ChartNamespace, "scraper-1", "b", "ReplicaSet", "cloudwatch-agent-cluster-scraper-7c", "7c"),
		pod(ChartNamespace, "ksm-1", "b", "ReplicaSet", "kube-state-metrics-9a", "9a"),
		pod(ChartNamespace, "ta-1", "b", "ReplicaSet", "cloudwatch-agent-target-allocator-1b", "1b"),
		pod(ChartNamespace, "scraper-ta-1", "b", "ReplicaSet", "cloudwatch-agent-cluster-scraper-target-allocator-2c", "2c"),
		// Not allowed.
		pod(ChartNamespace, "ksm-2", "a", "ReplicaSet", "kube-state-metrics-9a", "9a"),
		pod(ChartNamespace, "operator-1", "b", "ReplicaSet", "amazon-cloudwatch-observability-controller-manager-4d", "4d"),
		pod("kube-system", "coredns-1", "a", "ReplicaSet", "coredns-5e", "5e"),
		// Ignored: finished, or on the tools node.
		done,
		pod("kube-system", "kwok-controller-1", "c", "ReplicaSet", "kwok-controller-6f", "6f"),
	}
	got := DisallowedPods(pods, nodes)
	want := []string{
		"amazon-cloudwatch/ksm-2 (Deployment kube-state-metrics) on node a",
		"amazon-cloudwatch/operator-1 (Deployment amazon-cloudwatch-observability-controller-manager) on node b",
		"kube-system/coredns-1 (Deployment coredns) on node a",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("DisallowedPods =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
