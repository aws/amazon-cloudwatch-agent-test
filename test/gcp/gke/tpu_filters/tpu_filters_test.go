//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package tpu_filters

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

	// droppedMetric is in otelFilters.metricNames.exclude. The filter compares names exactly, so
	// droppedMetric+"_node" must still arrive.
	droppedMetric = "duty_cycle"
)

// idleMetrics are the only metrics an idle TPU node serves (confirmed on a real GKE v5e node).
var idleMetrics = []string{"tensorcore_utilization_node", "memory_bandwidth_utilization_node"}

// podMetrics that the namespaces test checks. duty_cycle is not here: the metricNames filter drops it.
var podMetrics = []string{"tensorcore_utilization", "memory_bandwidth_utilization", "memory_used", "memory_total"}

// podKeys are the pod attributes: the k8s.* keys at resource scope and the raw keys at datapoint scope.
var podKeys = []string{"k8s.pod.name", "k8s.namespace.name", "k8s.container.name", "pod", "namespace", "container"}

func nodeSelector(metric, node string) string {
	return fmt.Sprintf(`{"__name__"=%q,"@resource.k8s.cluster.name"=%q,"@resource.k8s.node.name"=%q}`,
		metric, cfg.ClusterName, node)
}

func clusterSelector(metric string) string {
	return fmt.Sprintf(`{"__name__"=%q,"@resource.k8s.cluster.name"=%q}`, metric, cfg.ClusterName)
}

// settled retries until problems(results) is empty, then returns the results.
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

// TestNamespaceFilter checks otelFilters.namespaces.exclude=[tpu-drop], for each pod metric:
//
//  1. keep node: every series carries the tpu-keep pod, namespace and container at resource and datapoint scope.
//  2. drop node: the device series still arrive, with none of podKeys at either scope. The filter removes the
//     pod attribution and never the data points.
//  3. no series of the metric carries the tpu-drop namespace, pod name or pod UID as an attribute value.
//
// The checks catch these chart faults:
//   - a filter that drops the data points of the tpu-drop pod: check 2 finds no series.
//   - a transform that cleans only the resource scope: the raw pod, namespace and container stay at datapoint
//     scope on the drop node, so check 2 and check 3 fail.
//   - a TPU pipeline without the device namespaces step: the drop node keeps its pod, so check 2 fails.
func TestNamespaceFilter(t *testing.T) {
	for _, metric := range podMetrics {
		metric := metric
		t.Run(metric, func(t *testing.T) {
			t.Parallel()
			settled(t, nodeSelector(metric, keepNode), func(rs []otelmetrics.MetricResult) []string {
				return expect(rs, hasKeepPod, "the tpu-keep pod")
			})
			settled(t, nodeSelector(metric, dropNode), func(rs []otelmetrics.MetricResult) []string {
				return expect(rs, hasNoPodKeys, "no pod keys")
			})
			// Check 3 runs after the keep and drop nodes report, so that an empty result cannot pass it.
			results, err := client.QueryComplete(context.Background(), clusterSelector(metric))
			require.NoError(t, err)
			for _, r := range results {
				for scope, labels := range map[string]map[string]string{"resource": r.Labels.Resource, "datapoint": r.Labels.Datapoint} {
					for k, v := range labels {
						assert.False(t, v == dropNamespace || v == dropPod || v == dropPodUID,
							"%s has the filtered pod value %q in %s at %s scope", metric, v, k, scope)
					}
				}
			}
		})
	}
}

// TestIdleNodeHasNoPodKeys checks that the idle node's series arrive with none of podKeys. An idle node serves
// only idleMetrics.
func TestIdleNodeHasNoPodKeys(t *testing.T) {
	for _, metric := range idleMetrics {
		metric := metric
		t.Run(metric, func(t *testing.T) {
			t.Parallel()
			settled(t, nodeSelector(metric, idleNode), func(rs []otelmetrics.MetricResult) []string {
				return expect(rs, hasNoPodKeys, "no pod keys")
			})
		})
	}
}

// TestMetricNameFilter checks otelFilters.metricNames.exclude=[duty_cycle]: duty_cycle is absent, and
// duty_cycle_node, which only has the same prefix, still arrives. The absence check runs after memory_used
// arrives from the two busy nodes, so the pipeline is known to export.
func TestMetricNameFilter(t *testing.T) {
	t.Parallel()
	for _, node := range []string{keepNode, dropNode} {
		settled(t, nodeSelector("memory_used", node), func(rs []otelmetrics.MetricResult) []string {
			if len(rs) == 0 {
				return []string{"no series from " + node}
			}
			return nil
		})
	}
	settled(t, clusterSelector(droppedMetric+"_node"), func(rs []otelmetrics.MetricResult) []string {
		if len(rs) == 0 {
			return []string{droppedMetric + "_node: no series; the filter must match the name exactly"}
		}
		return nil
	})
	results, err := client.QueryComplete(context.Background(), clusterSelector(droppedMetric))
	require.NoError(t, err, "querying %s", droppedMetric)
	assert.Empty(t, results, "%s present, but otelFilters.metricNames.exclude has it", droppedMetric)
}

// expect returns the series that fail pred, or "no series" for an empty result.
func expect(results []otelmetrics.MetricResult, pred func(otelmetrics.MetricResult) bool, what string) []string {
	if len(results) == 0 {
		return []string{"no series"}
	}
	var bad []string
	for _, r := range results {
		if !pred(r) {
			bad = append(bad, fmt.Sprintf("want %s, got resource %v, datapoint %v", what, r.Labels.Resource, r.Labels.Datapoint))
		}
	}
	return bad
}

func hasKeepPod(r otelmetrics.MetricResult) bool {
	return r.Labels.Resource["k8s.pod.name"] == keepPod &&
		r.Labels.Resource["k8s.namespace.name"] == keepNamespace &&
		r.Labels.Resource["k8s.container.name"] == keepContainer &&
		r.Labels.Datapoint["pod"] == keepPod &&
		r.Labels.Datapoint["namespace"] == keepNamespace &&
		r.Labels.Datapoint["container"] == keepContainer
}

func hasNoPodKeys(r otelmetrics.MetricResult) bool {
	for _, k := range podKeys {
		if _, ok := r.Labels.Resource[k]; ok {
			return false
		}
		if _, ok := r.Labels.Datapoint[k]; ok {
			return false
		}
	}
	return true
}
