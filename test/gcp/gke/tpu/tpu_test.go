//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package tpu

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

const (
	attempts      = 20
	retryInterval = 30 * time.Second

	scopeName = "tpu-device-plugin"
	// expectedResolution is the chart's otelContainerInsights.metricResolution default.
	expectedResolution = 30 * time.Second
)

// podMetrics are the TPU metrics that carry the pod using the TPU. Each also has a _node variant for the node
// as a whole, which carries no pod.
var podMetrics = []string{
	"tensorcore_utilization", "memory_bandwidth_utilization", "duty_cycle", "memory_used", "memory_total",
}

// podKeys are the pod attributes: the k8s.* keys at resource scope and the raw keys at datapoint scope.
var podKeys = []string{"k8s.pod.name", "k8s.namespace.name", "k8s.container.name", "pod", "namespace", "container"}

// idleMetrics are the only metrics an idle TPU node (no pod holds its TPUs) serves on :2112, confirmed on a
// real GKE v5e node. The pod metrics, duty_cycle_node, memory_used_node and memory_total_node appear only
// once a pod uses the node's TPUs.
var idleMetrics = []string{"tensorcore_utilization_node", "memory_bandwidth_utilization_node"}

func allMetrics() []string {
	all := append([]string{}, podMetrics...)
	for _, m := range podMetrics {
		all = append(all, m+"_node")
	}
	return all
}

func nodeSelector(metric, node string) string {
	return fmt.Sprintf(`{"__name__"=%q,"@resource.k8s.cluster.name"=%q,"@resource.k8s.node.name"=%q}`,
		metric, cfg.ClusterName, node)
}

func clusterSelector(metric string) string {
	return fmt.Sprintf(`{"__name__"=%q,"@resource.k8s.cluster.name"=%q}`, metric, cfg.ClusterName)
}

// settled retries until problems(results) is empty, and returns the results. Ingestion into CloudWatch takes a
// few minutes, so an empty or partial result early in the run is not a failure.
func settled(t *testing.T, selector string, problems func([]otelmetrics.MetricResult) []string) []otelmetrics.MetricResult {
	t.Helper()
	var last []string
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(retryInterval)
		}
		results, err := client.QueryComplete(context.Background(), selector)
		if err != nil {
			last = []string{err.Error()}
			continue
		}
		if last = problems(results); len(last) == 0 {
			return results
		}
	}
	t.Fatalf("%s after %d attempts:\n%s", selector, attempts, strings.Join(last, "\n"))
	return nil
}

func nonEmpty(results []otelmetrics.MetricResult) []string {
	if len(results) == 0 {
		return []string{"no series"}
	}
	return nil
}

// TestEveryMetricFromEveryTPUNode checks that all ten allowlisted metrics arrive from the busy node, and that
// each idle node reports the metrics an idle node serves (idleMetrics): the node scrape works on a TPU with no
// pod too.
func TestEveryMetricFromEveryTPUNode(t *testing.T) {
	for _, metric := range allMetrics() {
		metric := metric
		t.Run(busyNode+"/"+metric, func(t *testing.T) {
			t.Parallel()
			settled(t, nodeSelector(metric, busyNode), nonEmpty)
		})
	}
	for _, node := range idleNodes {
		for _, metric := range idleMetrics {
			node, metric := node, metric
			t.Run(node+"/"+metric, func(t *testing.T) {
				t.Parallel()
				settled(t, nodeSelector(metric, node), nonEmpty)
			})
		}
	}
}

// TestNoTPUSeriesFromOtherNodes checks that nodes without the cloud.google.com/gke-tpu-accelerator label report
// no TPU series: every series of a TPU metric comes from a TPU node.
func TestNoTPUSeriesFromOtherNodes(t *testing.T) {
	tpu := map[string]bool{}
	for _, n := range tpuNodes {
		tpu[n] = true
	}
	for _, metric := range allMetrics() {
		metric := metric
		t.Run(metric, func(t *testing.T) {
			t.Parallel()
			// Wait until the TPU nodes report, so that an empty result for the other nodes is meaningful.
			results := settled(t, clusterSelector(metric), nonEmpty)
			for _, r := range results {
				node := r.Labels.Resource["k8s.node.name"]
				assert.True(t, tpu[node], "%s from node %q, which is not a TPU node (TPU nodes %v)", metric, node, tpuNodes)
			}
		})
	}
}

// TestScope checks the instrumentation scope of the pipeline: the name, and cloudwatch.pipeline=tpu.
func TestScope(t *testing.T) {
	for _, metric := range allMetrics() {
		metric := metric
		t.Run(metric, func(t *testing.T) {
			t.Parallel()
			for _, r := range settled(t, clusterSelector(metric), nonEmpty) {
				assert.Equal(t, scopeName, r.Labels.Instrumentation["@name"], "%s scope name", metric)
				assert.Equal(t, "tpu", r.Labels.Instrumentation["cloudwatch.pipeline"], "%s cloudwatch.pipeline", metric)
			}
		})
	}
}

// TestPodAttribution checks, for the node that holds the workload and for an idle node:
//   - on the busy node, the pod metrics carry the tpu-load pod, namespace and container at resource scope
//     (k8s.*) and datapoint scope (pod, namespace, container)
//   - on the busy node, the _node metrics carry none of podKeys
//   - on idle nodes, the metrics they serve (idleMetrics) carry none of podKeys
func TestPodAttribution(t *testing.T) {
	for _, metric := range podMetrics {
		metric := metric
		t.Run("busy/"+metric, func(t *testing.T) {
			t.Parallel()
			results := settled(t, nodeSelector(metric, busyNode), func(rs []otelmetrics.MetricResult) []string {
				if len(rs) == 0 {
					return []string{"no series"}
				}
				var bad []string
				for _, r := range rs {
					if !hasBusyPod(r) {
						bad = append(bad, fmt.Sprintf("resource %v, datapoint %v", r.Labels.Resource, r.Labels.Datapoint))
					}
				}
				return bad
			})
			// The raw keys exist at datapoint scope only.
			require.NoError(t, otelmetrics.CheckRawLabelsNotAtResourceScope(metric, results, []string{"pod", "namespace", "container"}))
		})
		t.Run("busy/"+metric+"_node", func(t *testing.T) {
			t.Parallel()
			settled(t, nodeSelector(metric+"_node", busyNode), noPodKeys)
		})
	}
	// An idle node serves only idleMetrics, and none of them carries a pod.
	for _, node := range idleNodes {
		for _, metric := range idleMetrics {
			node, metric := node, metric
			t.Run("idle/"+node+"/"+metric, func(t *testing.T) {
				t.Parallel()
				settled(t, nodeSelector(metric, node), noPodKeys)
			})
		}
	}
}

func hasBusyPod(r otelmetrics.MetricResult) bool {
	return r.Labels.Resource["k8s.pod.name"] == busyPod &&
		r.Labels.Resource["k8s.namespace.name"] == workloadNamespace &&
		r.Labels.Resource["k8s.container.name"] == busyContainer &&
		r.Labels.Datapoint["pod"] == busyPod &&
		r.Labels.Datapoint["namespace"] == workloadNamespace &&
		r.Labels.Datapoint["container"] == busyContainer
}

// noPodKeys returns the series that carry any of podKeys, or "no series" for an empty result.
func noPodKeys(results []otelmetrics.MetricResult) []string {
	if len(results) == 0 {
		return []string{"no series"}
	}
	var bad []string
	for _, r := range results {
		for _, k := range podKeys {
			if v, ok := r.Labels.Resource[k]; ok {
				bad = append(bad, fmt.Sprintf("resource %s=%q", k, v))
			}
			if v, ok := r.Labels.Datapoint[k]; ok {
				bad = append(bad, fmt.Sprintf("datapoint %s=%q", k, v))
			}
		}
	}
	return bad
}

// TestHygiene checks the chart-wide steps of the pipeline on every metric: the deprecated semconv attributes
// the Prometheus receiver adds are gone, and the GCP cloud attributes are set by resource detection.
func TestHygiene(t *testing.T) {
	for _, metric := range allMetrics() {
		metric := metric
		t.Run(metric, func(t *testing.T) {
			t.Parallel()
			results := settled(t, clusterSelector(metric), nonEmpty)
			require.NoError(t, otelmetrics.CheckDeprecatedSemconvRemoved(metric, results))
			for _, r := range results {
				assert.Equal(t, "gcp", r.Labels.Resource["cloud.provider"], "%s cloud.provider", metric)
				assert.Equal(t, "gcp_kubernetes_engine", r.Labels.Resource["cloud.platform"], "%s cloud.platform", metric)
			}
		})
	}
}

// TestNoDuplicateSeries checks that one metric on one node has no duplicate series, which a pipeline that
// exports one batch with a schema URL and one without would produce.
func TestNoDuplicateSeries(t *testing.T) {
	t.Parallel()
	for _, node := range idleNodes {
		node := node
		t.Run(node, func(t *testing.T) {
			t.Parallel()
			results := settled(t, nodeSelector(idleMetrics[0], node), nonEmpty)
			seen := map[string]bool{}
			for _, r := range results {
				key := fmt.Sprintf("%v|%v", r.Labels.Resource, r.Labels.Datapoint)
				assert.False(t, seen[key], "duplicate %s series on %s: %s", idleMetrics[0], node, key)
				seen[key] = true
			}
		})
	}
}

// TestResolution checks that duty_cycle is scraped about every 30 seconds, by counting samples in a five
// minute range.
func TestResolution(t *testing.T) {
	t.Parallel()
	settled(t, nodeSelector("duty_cycle", busyNode), nonEmpty)
	end := time.Now()
	start := end.Add(-5 * time.Minute)
	promql := fmt.Sprintf(`{"__name__"="duty_cycle","@resource.k8s.cluster.name"=%q,"@resource.k8s.node.name"=%q}`,
		otelmetrics.EscapePromQLValue(cfg.ClusterName), busyNode)
	results, err := client.QueryRange(context.Background(), promql, start, end, expectedResolution)
	require.NoError(t, err)
	require.NotEmpty(t, results, "no duty_cycle range results")
	best := 0
	for _, r := range results {
		if len(r.Timestamps) > best {
			best = len(r.Timestamps)
		}
	}
	want := int(5*time.Minute/expectedResolution) + 1
	require.GreaterOrEqual(t, best, want/2, "duty_cycle: %d samples in 5 minutes, want at least %d for %v resolution", best, want/2, expectedResolution)
}
