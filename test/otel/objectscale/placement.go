// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Package objectscale measures the chart's agents on a cluster filled with
// Kubernetes objects by kwok (fake nodes, and pods on them that run nothing).
//
// Three real nodes keep the measurement clean: node A (label and taint
// perf-role=measured) runs only the node agent under measurement, besides
// node-level DaemonSets; node B (perf-role=agents) runs the measured
// cluster-level agents; node C (perf-role=tools) runs the operator and test
// tooling such as the kwok controller. Fake nodes carry the label type=kwok.
//
// terraform/eks/daemon/otel-objectscale builds the cluster and runs the suite.
package objectscale

import (
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	// ChartNamespace is where the chart installs its workloads.
	ChartNamespace = "amazon-cloudwatch"

	perfRoleLabel = "perf-role"
	roleMeasured  = "measured"
	roleAgents    = "agents"
	roleTools     = "tools"

	kwokTypeLabel = "type"
	kwokTypeValue = "kwok"
)

// Measured roles and the workload each one is.
const (
	RoleNodeAgent                     = "node-agent"
	RoleClusterScraper                = "cluster-scraper"
	RoleTargetAllocator               = "target-allocator"
	RoleClusterScraperTargetAllocator = "cluster-scraper-target-allocator"
	RoleKubeStateMetrics              = "kube-state-metrics"
)

// Workload names the chart renders with default names.
const (
	nodeAgentDaemonSet    = "cloudwatch-agent"
	nodeExporterDaemonSet = "node-exporter"
)

// MeasuredDeployments maps each cluster-level role to its Deployment.
var MeasuredDeployments = map[string]string{
	RoleClusterScraper:                "cloudwatch-agent-cluster-scraper",
	RoleTargetAllocator:               "cloudwatch-agent-target-allocator",
	RoleClusterScraperTargetAllocator: "cloudwatch-agent-cluster-scraper-target-allocator",
	RoleKubeStateMetrics:              "kube-state-metrics",
}

// ClusterNodes sorts a cluster's nodes by role.
type ClusterNodes struct {
	Measured string
	Agents   string
	Tools    string
	Kwok     []string
	// Real counts nodes that are not kwok nodes.
	Real int
}

// ClassifyNodes finds the measured, agents and tools nodes (exactly one
// each) and the kwok nodes.
func ClassifyNodes(nodes []corev1.Node) (ClusterNodes, error) {
	var c ClusterNodes
	byRole := map[string][]string{}
	for _, n := range nodes {
		if n.Labels[kwokTypeLabel] == kwokTypeValue {
			c.Kwok = append(c.Kwok, n.Name)
			continue
		}
		c.Real++
		if role := n.Labels[perfRoleLabel]; role != "" {
			byRole[role] = append(byRole[role], n.Name)
		}
	}
	for _, r := range []struct {
		role string
		dst  *string
	}{{roleMeasured, &c.Measured}, {roleAgents, &c.Agents}, {roleTools, &c.Tools}} {
		if len(byRole[r.role]) != 1 {
			return c, fmt.Errorf("want exactly one node with %s=%s, have %v", perfRoleLabel, r.role, byRole[r.role])
		}
		*r.dst = byRole[r.role][0]
	}
	sort.Strings(c.Kwok)
	return c, nil
}

// ReadyKwokNodes returns the kwok nodes whose Ready condition has been true
// since at least minReady before now.
func ReadyKwokNodes(nodes []corev1.Node, now time.Time, minReady time.Duration) []string {
	var out []string
	for _, n := range nodes {
		if n.Labels[kwokTypeLabel] != kwokTypeValue {
			continue
		}
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue &&
				!cond.LastTransitionTime.Time.After(now.Add(-minReady)) {
				out = append(out, n.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// PodOwner returns the kind and name of the workload that owns a pod: the
// DaemonSet, the Deployment behind its ReplicaSet, or the direct owner.
func PodOwner(pod corev1.Pod) (kind, name string) {
	for _, ref := range pod.OwnerReferences {
		if ref.Controller == nil || !*ref.Controller {
			continue
		}
		if ref.Kind == "ReplicaSet" {
			if hash := pod.Labels["pod-template-hash"]; hash != "" && strings.HasSuffix(ref.Name, "-"+hash) {
				return "Deployment", strings.TrimSuffix(ref.Name, "-"+hash)
			}
		}
		return ref.Kind, ref.Name
	}
	return "", ""
}

// ChartPodsOnKwokNodes lists the chart's pods scheduled on a kwok node.
func ChartPodsOnKwokNodes(pods []corev1.Pod, kwokNodes []string) []string {
	kwok := toSet(kwokNodes)
	var out []string
	for _, p := range pods {
		if p.Namespace == ChartNamespace && kwok[p.Spec.NodeName] {
			kind, name := PodOwner(p)
			out = append(out, fmt.Sprintf("%s/%s (%s %s) on kwok node %s", p.Namespace, p.Name, kind, name, p.Spec.NodeName))
		}
	}
	sort.Strings(out)
	return out
}

// DaemonSetsTargetingKwokNodes lists the chart's DaemonSets that want more
// pods than there are real nodes, meaning their node affinity admits kwok
// nodes. It catches a missing kwok exclusion even before the pods exist.
func DaemonSetsTargetingKwokNodes(daemonSets []appsv1.DaemonSet, realNodes int) []string {
	var out []string
	for _, ds := range daemonSets {
		if ds.Namespace == ChartNamespace && int(ds.Status.DesiredNumberScheduled) > realNodes {
			out = append(out, fmt.Sprintf("DaemonSet %s/%s wants %d pods on a cluster with %d real nodes",
				ds.Namespace, ds.Name, ds.Status.DesiredNumberScheduled, realNodes))
		}
	}
	sort.Strings(out)
	return out
}

// allowRule admits pods of one workload; Name "*" admits every workload of
// the kind in the namespace.
type allowRule struct {
	Namespace, Kind, Name string
}

func (r allowRule) admits(namespace, kind, name string) bool {
	return r.Namespace == namespace && r.Kind == kind && (r.Name == "*" || r.Name == name)
}

// nodeLevelRules admit the pods every node runs: EKS's own DaemonSets
// (aws-node, kube-proxy, the Pod Identity agent), the node agent and
// node-exporter, which the node agent scrapes on its own node.
var nodeLevelRules = []allowRule{
	{"kube-system", "DaemonSet", "*"},
	{ChartNamespace, "DaemonSet", nodeAgentDaemonSet},
	{ChartNamespace, "DaemonSet", nodeExporterDaemonSet},
}

// allowedRules returns what may run on the measured and agents nodes.
func allowedRules() (measured, agents []allowRule) {
	measured = append([]allowRule(nil), nodeLevelRules...)
	agents = append([]allowRule(nil), nodeLevelRules...)
	names := make([]string, 0, len(MeasuredDeployments))
	for _, d := range MeasuredDeployments {
		names = append(names, d)
	}
	sort.Strings(names)
	for _, d := range names {
		agents = append(agents, allowRule{ChartNamespace, "Deployment", d})
	}
	return measured, agents
}

// DisallowedPods lists pods on the measured or agents node that are not
// allowed there, so that nothing else competes with the measured agents.
func DisallowedPods(pods []corev1.Pod, nodes ClusterNodes) []string {
	measured, agents := allowedRules()
	rulesByNode := map[string][]allowRule{nodes.Measured: measured, nodes.Agents: agents}
	var out []string
	for _, p := range pods {
		rules, watched := rulesByNode[p.Spec.NodeName]
		if !watched || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		kind, name := PodOwner(p)
		ok := false
		for _, r := range rules {
			if r.admits(p.Namespace, kind, name) {
				ok = true
				break
			}
		}
		if !ok {
			out = append(out, fmt.Sprintf("%s/%s (%s %s) on node %s", p.Namespace, p.Name, kind, name, p.Spec.NodeName))
		}
	}
	sort.Strings(out)
	return out
}

func toSet(items []string) map[string]bool {
	s := make(map[string]bool, len(items))
	for _, i := range items {
		s[i] = true
	}
	return s
}
