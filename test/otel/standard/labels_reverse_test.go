//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package standard

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

// ---------------------------------------------------------------------------
// Reverse label reconciliation. TestNodeLabelsMatchKubernetesAPI checks that
// every k8s.node.label.* on a metric exists on the node; it cannot notice a
// label that never arrived. These tests start from the Kubernetes API instead:
// every node and pod label the running denylist does not match must arrive with
// the same value, and every label it matches must not. The expectation comes
// from the cluster and the live configuration; the one maintained list is the
// never-denied attributes, which stops an over-broad denylist entry passing.
//
// Labels reach metrics on two paths, each with its own k8sattributes extraction
// and denylist: the cluster scraper's kube-state-metrics pipeline, which reports
// every node and pod, and the node agent's kubeletstats pipeline, which reports
// the nodes and pods where the agent runs. Both are queried cluster-wide, so the
// clusterHostTypes pin does not limit them. Every object a path reports must
// have a series, or an object that lost all of its series would pass: every
// node and pod on the cluster scraper path, and on the node agent path every
// node with a ready agent pod and every running pod on such a node. Each pass
// reads the API, then every series at one evaluation time, so the two sides are
// seconds apart. A label change or a new object reaches the API before the next
// collection is ingested, so failed objects are re-read every recheckEvery for up
// to recheckFor, and an object fails if it failed every pass. Churn cannot
// explain a denied label that arrived, so a leak in any pass fails at once. The
// four paths run in parallel, within the client's request limit.
// ---------------------------------------------------------------------------

const (
	agentNamespace          = "amazon-cloudwatch"
	nodeAgentConfigMap      = "cloudwatch-agent"
	nodeAgentDaemonSet      = "cloudwatch-agent"
	clusterScraperConfigMap = "cloudwatch-agent-cluster-scraper"
	otelConfigKey           = "cwagentotelconfig.yaml"

	// recheckEvery is about one collection interval of either agent. recheckFor
	// covers two intervals plus a slow ingestion.
	recheckEvery = 20 * time.Second
	recheckFor   = 3 * time.Minute
)

// agentConfig reads the collector configuration an agent is running. The
// namespace, ConfigMap names and key are the chart's; if one is not found, the
// test fails with what it looked for and what is there.
func agentConfig(t *testing.T, configMap string) string {
	t.Helper()
	ctx := context.Background()
	cs := k8sClientset(t)
	cm, err := cs.CoreV1().ConfigMaps(agentNamespace).Get(ctx, configMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, nsErr := cs.CoreV1().Namespaces().Get(ctx, agentNamespace, metav1.GetOptions{}); apierrors.IsNotFound(nsErr) {
			t.Fatalf("namespace %s not found: the label tests read the agents' collector configuration from the chart's ConfigMaps there", agentNamespace)
		}
		list, listErr := cs.CoreV1().ConfigMaps(agentNamespace).List(ctx, metav1.ListOptions{})
		require.NoError(t, listErr, "listing ConfigMaps in %s", agentNamespace)
		var withKey []string
		for _, c := range list.Items {
			if _, ok := c.Data[otelConfigKey]; ok {
				withKey = append(withKey, c.Name)
			}
		}
		sort.Strings(withKey)
		t.Fatalf("ConfigMap %s/%s not found; ConfigMaps there with a %s key: %v", agentNamespace, configMap, otelConfigKey, withKey)
	}
	require.NoError(t, err, "reading ConfigMap %s/%s", agentNamespace, configMap)
	raw, ok := cm.Data[otelConfigKey]
	if !ok {
		t.Fatalf("ConfigMap %s/%s has no %s key; its keys: %v", agentNamespace, configMap, otelConfigKey, otelmetrics.SortedKeys(cm.Data))
	}
	return raw
}

// agentDenylist reads the attribute-limit configuration an agent is running.
func agentDenylist(t *testing.T, configMap string) otelmetrics.AttributeDenylist {
	t.Helper()
	d, err := otelmetrics.ParseAttributeDenylist(agentConfig(t, configMap))
	require.NoError(t, err, "ConfigMap %s/%s", agentNamespace, configMap)
	return d
}

func TestDenylistSparesNeverDeniedAttributes(t *testing.T) {
	for _, configMap := range []string{nodeAgentConfigMap, clusterScraperConfigMap} {
		t.Run(configMap, func(t *testing.T) {
			d := agentDenylist(t, configMap)
			for _, v := range d.NeverDeniedViolations() {
				t.Errorf("%s: %s", d.Processor, v)
			}
		})
	}
}

// reconcilePass reads both sides once and reconciles them.
type reconcilePass func(t *testing.T) otelmetrics.ObjectReconciliation

// reconcilePoll runs pass and, while an object fails for a reason churn can
// explain, runs it again every recheckEvery until the next pass would start after
// recheckFor. It reports every object that leaked a denied label in any pass,
// and the other objects that failed every pass, with their state in the last one.
func reconcilePoll(t *testing.T, kind string, pass reconcilePass) {
	t.Helper()
	first := pass(t)
	t.Logf("reconciled %d %ss, %d labels, %d series at the attribute cap, %d failed, %d only at the cap, %d of %d required with no series",
		first.Objects, kind, first.Labels, first.AtCap, len(first.Failed), len(first.CapOnly), len(first.NoSeries), first.Required)
	require.NotZero(t, first.Required, "the Kubernetes API listed no %s that must have a series", kind)
	require.NotZero(t, first.Objects, "no series matched a %s from the Kubernetes API", kind)
	require.NotZero(t, first.Labels, "%ss matched but carried no checkable label", kind)
	passes := []otelmetrics.ObjectReconciliation{first}
	failures := otelmetrics.NewPollFailures(passes)
	start, deadline := time.Now(), time.Now().Add(recheckFor)
	for len(failures.Persistent) > 0 && !time.Now().Add(recheckEvery).After(deadline) {
		t.Logf("%d %ss failed; re-reading the API and the metrics in %s to separate label churn and new objects from a real drop",
			len(failures.Persistent), kind, recheckEvery)
		time.Sleep(recheckEvery)
		passes = append(passes, pass(t))
		failures = otelmetrics.NewPollFailures(passes)
	}
	for _, key := range otelmetrics.SortedKeys(failures.Leaked) {
		diff := failures.Leaked[key]
		t.Errorf("%s %s: denied but present %v (missing %v, value mismatch %v)", kind, key, diff.Leaked, diff.Missing, diff.Mismatched)
	}
	if len(failures.Persistent) == 0 {
		return
	}
	t.Logf("%d %ss still failed after %d passes in %s", len(failures.Persistent), kind, len(passes), time.Since(start).Round(time.Second))
	last := passes[len(passes)-1]
	capOnly := map[string]bool{}
	for _, key := range last.CapOnly {
		capOnly[key] = true
	}
	for _, key := range failures.Persistent {
		diff, failed := last.Failed[key]
		switch {
		case failed:
			t.Errorf("%s %s: missing %v, value mismatch %v", kind, key, diff.Missing, diff.Mismatched)
		case capOnly[key]:
			t.Errorf("%s %s: every series is at the attribute cap and lacks an expected label, so its labels cannot be checked", kind, key)
		default:
			t.Errorf("%s %s: no series", kind, key)
		}
	}
}

// agentNodes returns the listed nodes where a node agent pod is ready.
func agentNodes(gt *k8sGroundTruth) map[string]bool {
	nodes := map[string]bool{}
	for _, p := range gt.pods {
		if p.Namespace != agentNamespace || p.DeletionTimestamp != nil || !ownedByDaemonSet(p, nodeAgentDaemonSet) {
			continue
		}
		if _, listed := gt.nodes[p.Spec.NodeName]; !listed {
			continue // it left between the two reads
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				nodes[p.Spec.NodeName] = true
			}
		}
	}
	return nodes
}

func ownedByDaemonSet(p corev1.Pod, name string) bool {
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" && o.Name == name {
			return true
		}
	}
	return false
}

// everyNode and everyPod are the objects that must have a series on the cluster
// scraper path, because kube-state-metrics reports every object the API lists.
func everyNode(gt *k8sGroundTruth) []string {
	keys := make([]string, 0, len(gt.nodes))
	for name := range gt.nodes {
		keys = append(keys, name)
	}
	return keys
}

func everyPod(gt *k8sGroundTruth) []string {
	keys := make([]string, 0, len(gt.pods))
	for key := range gt.pods {
		keys = append(keys, key)
	}
	return keys
}

// nodesWithAgent and runningPodsWithAgent are the objects that must have a series
// on the node agent path, which reports its own node and the pods running there.
func nodesWithAgent(gt *k8sGroundTruth) []string {
	var keys []string
	for name := range agentNodes(gt) {
		keys = append(keys, name)
	}
	return keys
}

func runningPodsWithAgent(gt *k8sGroundTruth) []string {
	agents := agentNodes(gt)
	var keys []string
	for key, p := range gt.pods {
		// A terminating pod can stop reporting before the API drops it.
		if agents[p.Spec.NodeName] && p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
			keys = append(keys, key)
		}
	}
	return keys
}

// freshGroundTruth lists the nodes and pods now, unlike the session-wide getGroundTruth.
func freshGroundTruth(t *testing.T) *k8sGroundTruth {
	t.Helper()
	gt, err := snapshotGroundTruth(k8sClientset(t))
	require.NoError(t, err, "listing nodes and pods")
	return gt
}

// queryAllSeries returns every series of a metric in this cluster, on every node,
// evaluated at one time.
func queryAllSeries(t *testing.T, metric string) []otelmetrics.MetricResult {
	t.Helper()
	results, err := client.QueryComplete(context.Background(), fmt.Sprintf(
		`{"__name__"="%s","@resource.k8s.cluster.name"="%s"}`,
		otelmetrics.EscapePromQLValue(metric), otelmetrics.EscapePromQLValue(cfg.ClusterName)))
	require.NoError(t, err, "querying %s", metric)
	require.NotEmpty(t, results, "%s not available", metric)
	return results
}

// labelPath is one metric that carries an object's labels, one series per object,
// the agent whose denylist the series went through, and the objects that must
// have a series.
type labelPath struct {
	agent, metric, configMap string
	required                 func(*k8sGroundTruth) []string
}

func TestNodeLabelsReachMetrics(t *testing.T) {
	t.Parallel()
	for _, p := range []labelPath{
		{"cluster-scraper", "kube_node_info", clusterScraperConfigMap, everyNode},
		{"node-agent", "k8s.node.cpu.usage", nodeAgentConfigMap, nodesWithAgent},
	} {
		p := p
		t.Run(p.agent, func(t *testing.T) {
			t.Parallel()
			d := agentDenylist(t, p.configMap)
			reconcilePoll(t, "node", func(t *testing.T) otelmetrics.ObjectReconciliation {
				gt := freshGroundTruth(t)
				return otelmetrics.ReconcileObjects(queryAllSeries(t, p.metric),
					func(l otelmetrics.MetricLabels) (string, map[string]string, bool) {
						name := l.Resource["k8s.node.name"]
						node, ok := gt.nodes[name] // absent if it joined or left between the two reads
						return name, node.Labels, ok
					}, p.required(gt), "k8s.node.label.", d)
			})
		})
	}
}

func TestPodLabelsReachMetrics(t *testing.T) {
	t.Parallel()
	for _, p := range []labelPath{
		{"cluster-scraper", "kube_pod_info", clusterScraperConfigMap, everyPod},
		{"node-agent", "k8s.pod.cpu.usage", nodeAgentConfigMap, runningPodsWithAgent},
	} {
		p := p
		t.Run(p.agent, func(t *testing.T) {
			t.Parallel()
			d := agentDenylist(t, p.configMap)
			reconcilePoll(t, "pod", func(t *testing.T) otelmetrics.ObjectReconciliation {
				gt := freshGroundTruth(t)
				return otelmetrics.ReconcileObjects(queryAllSeries(t, p.metric),
					func(l otelmetrics.MetricLabels) (string, map[string]string, bool) {
						key := l.Resource["k8s.namespace.name"] + "/" + l.Resource["k8s.pod.name"]
						pod, ok := gt.pods[key] // absent if it was created or deleted between the two reads
						return key, pod.Labels, ok
					}, p.required(gt), "k8s.pod.label.", d)
			})
		})
	}
}
