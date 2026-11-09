//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Package standard contains cross-source label decoration tests for the standard cluster.
package standard

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

// ---------------------------------------------------------------------------
// TestClusterIdentity — every metric must identify the cluster.
// ---------------------------------------------------------------------------

func TestClusterIdentity(t *testing.T) {
	for _, metricName := range allMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.True(t, len(results) > 0,
				"%s returned 0 results when filtering by @resource.k8s.cluster.name=%s",
				metricName, cfg.ClusterName)
			for _, r := range results {
				require.Equal(t, cfg.ClusterName, r.Labels.Resource["k8s.cluster.name"],
					"%s cluster name", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestAWSLabels — every metric must have @aws.account and @aws.region.
// ---------------------------------------------------------------------------

func TestAWSLabels(t *testing.T) {
	for _, metricName := range allMetricNames() {
		t.Run(metricName+"/account", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				acct, ok := r.Labels.AWS["account"]
				require.True(t, ok, "%s missing @aws.account", metricName)
				require.Equal(t, 12, len(acct), "%s @aws.account length", metricName)
			}
		})
		t.Run(metricName+"/region", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				region, ok := r.Labels.AWS["region"]
				require.True(t, ok, "%s missing @aws.region", metricName)
				require.True(t, region != "", "%s has empty @aws.region", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestInstrumentationLabels — every metric must have instrumentation scope.
// ---------------------------------------------------------------------------

func TestInstrumentationLabels(t *testing.T) {
	for _, metricName := range allMetricNames() {
		t.Run(metricName+"/name", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				name, ok := r.Labels.Instrumentation["@name"]
				require.True(t, ok, "%s missing @instrumentation.@name", metricName)
				require.True(t, name != "", "%s has empty @instrumentation.@name", metricName)
			}
		})
		t.Run(metricName+"/version", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				_, ok := r.Labels.Instrumentation["@version"]
				require.True(t, ok, "%s missing @instrumentation.@version", metricName)
			}
		})
		t.Run(metricName+"/cloudwatch_source", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				src, ok := r.Labels.Instrumentation["cloudwatch.source"]
				require.True(t, ok, "%s missing @instrumentation.cloudwatch.source", metricName)
				require.Equal(t, "cloudwatch-agent", src, "%s @instrumentation.cloudwatch.source", metricName)
			}
		})
		t.Run(metricName+"/cloudwatch_solution", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				sol, ok := r.Labels.Instrumentation["cloudwatch.solution"]
				require.True(t, ok, "%s missing @instrumentation.cloudwatch.solution", metricName)
				require.Equal(t, "k8s-otel-container-insights", sol, "%s @instrumentation.cloudwatch.solution", metricName)
			}
		})
		t.Run(metricName+"/cloudwatch_pipeline", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				_, ok := r.Labels.Instrumentation["cloudwatch.pipeline"]
				require.True(t, ok, "%s missing @instrumentation.cloudwatch.pipeline", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestScopeNameAndVersionPerSource — standard cluster sources only.
// ---------------------------------------------------------------------------

func TestScopeNameAndVersionPerSource(t *testing.T) {
	gt := getGroundTruth(t)

	agentVersion := imageTagFromPod(t, gt, "amazon-cloudwatch", "app.kubernetes.io/name", "cloudwatch-agent")
	if agentVersion == "latest" || agentVersion == "" || len(agentVersion) >= 32 {
		results, err := queryCache.Get(context.Background(), "container_cpu_usage_seconds_total")
		if err == nil && len(results) > 0 {
			agentVersion = results[0].Labels.Instrumentation["@version"]
		}
	}
	nodeExporterVersion := imageTagFromPod(t, gt, "amazon-cloudwatch", "k8s-app", "node-exporter")
	ksmVersion := imageTagFromPod(t, gt, "amazon-cloudwatch", "app.kubernetes.io/component", "kube-state-metrics")
	controlPlaneVersion := k8sServerVersion(t)

	t.Logf("agent=%s node_exporter=%s ksm=%s k8s=%s",
		agentVersion, nodeExporterVersion, ksmVersion, controlPlaneVersion)

	tests := []struct {
		source, metric, wantName, wantVersion, wantPipeline string
	}{
		{"node_exporter", "node_cpu_seconds_total", "github.com/prometheus/node_exporter", nodeExporterVersion, "node-exporter"},
		{"cadvisor", "container_cpu_usage_seconds_total", "github.com/google/cadvisor", agentVersion, "cadvisor"},
		{"kubeletstats", "k8s.node.cpu.usage", scopeKubeletstats, agentVersion, "kubeletstats"},
		{"control_plane", "apiserver_request_total", scopePrometheus, controlPlaneVersion, "apiserver"},
		{"kube_state_metrics", "kube_deployment_status_replicas_ready", "github.com/kubernetes/kube-state-metrics", ksmVersion, "kube-state-metrics"},
	}

	for _, tc := range tests {
		t.Run(tc.source+"/name", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), tc.metric)
			require.NoError(t, err, "querying %s", tc.metric)
			require.NotEmpty(t, results, "%s not available", tc.metric)
			require.Equal(t, tc.wantName, results[0].Labels.Instrumentation["@name"], "%s scope name", tc.source)
		})
		t.Run(tc.source+"/version", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), tc.metric)
			require.NoError(t, err, "querying %s", tc.metric)
			require.NotEmpty(t, results, "%s not available", tc.metric)
			require.Equal(t, tc.wantVersion, results[0].Labels.Instrumentation["@version"], "%s scope version", tc.source)
		})
		t.Run(tc.source+"/pipeline", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), tc.metric)
			require.NoError(t, err, "querying %s", tc.metric)
			require.NotEmpty(t, results, "%s not available", tc.metric)
			pipeline, ok := results[0].Labels.Instrumentation["cloudwatch.pipeline"]
			require.True(t, ok, "%s missing @instrumentation.cloudwatch.pipeline", tc.source)
			require.Equal(t, tc.wantPipeline, pipeline, "%s cloudwatch.pipeline", tc.source)
		})
	}
}

// ---------------------------------------------------------------------------
// TestCloudResourceDetection — cloud.* resource attributes from resourcedetection.
// ---------------------------------------------------------------------------

func TestCloudResourceDetection(t *testing.T) {
	for _, metricName := range hostEnrichedMetricNames() {
		t.Run(metricName+"/provider", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				require.Equal(t, "aws", r.Labels.Resource["cloud.provider"], "%s cloud.provider", metricName)
			}
		})
		t.Run(metricName+"/platform", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				platform := r.Labels.Resource["cloud.platform"]
				require.True(t, platform == "aws_eks" || platform == "aws_ec2",
					"%s cloud.platform=%q, want aws_eks or aws_ec2", metricName, platform)
			}
		})
		t.Run(metricName+"/region", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				region, ok := r.Labels.Resource["cloud.region"]
				require.True(t, ok, "%s missing @resource.cloud.region", metricName)
				require.True(t, region != "", "%s has empty @resource.cloud.region", metricName)
			}
		})
		t.Run(metricName+"/availability_zone", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				az, ok := r.Labels.Resource["cloud.availability_zone"]
				require.True(t, ok, "%s missing @resource.cloud.availability_zone", metricName)
				require.True(t, az != "", "%s has empty @resource.cloud.availability_zone", metricName)
			}
		})
		t.Run(metricName+"/account_id", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				acctID, ok := r.Labels.Resource["cloud.account.id"]
				require.True(t, ok, "%s missing @resource.cloud.account.id", metricName)
				require.Equal(t, 12, len(acctID), "%s cloud.account.id length", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestHostResourceDetection — host.* resource attributes from resourcedetection.
// ---------------------------------------------------------------------------

func TestHostResourceDetection(t *testing.T) {
	for _, metricName := range hostEnrichedMetricNames() {
		t.Run(metricName+"/host_id", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				hostID, ok := r.Labels.Resource["host.id"]
				require.True(t, ok, "%s missing @resource.host.id", metricName)
				require.True(t, strings.HasPrefix(hostID, "i-"),
					"%s host.id should start with 'i-', got '%s'", metricName, hostID)
			}
		})
		t.Run(metricName+"/host_type", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				hostType, ok := r.Labels.Resource["host.type"]
				require.True(t, ok, "%s missing @resource.host.type", metricName)
				require.True(t, hostType != "", "%s has empty @resource.host.type", metricName)
			}
		})
		t.Run(metricName+"/host_name", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				hostName, ok := r.Labels.Resource["host.name"]
				require.True(t, ok, "%s missing @resource.host.name", metricName)
				require.True(t, hostName != "", "%s has empty @resource.host.name", metricName)
			}
		})
		t.Run(metricName+"/host_image_id", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				imageID, ok := r.Labels.Resource["host.image.id"]
				require.True(t, ok, "%s missing @resource.host.image.id", metricName)
				require.True(t, strings.HasPrefix(imageID, "ami-"),
					"%s host.image.id should start with 'ami-', got '%s'", metricName, imageID)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestNodeMetricLabels — k8s.node.name on DaemonSet metrics, k8s.node.uid on enriched.
// ---------------------------------------------------------------------------

func TestNodeMetricLabels(t *testing.T) {
	for _, metricName := range daemonsetMetricNames() {
		t.Run(metricName+"/node_name", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				nodeName, ok := r.Labels.Resource["k8s.node.name"]
				require.True(t, ok, "%s missing @resource.k8s.node.name (host: %s)",
					metricName, r.Labels.Resource["host.name"])
				require.True(t, nodeName != "", "%s has empty @resource.k8s.node.name", metricName)
			}
		})
	}

	for _, metricName := range nodeLabelEnrichedNames() {
		t.Run(metricName+"/node_uid", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				uid, ok := r.Labels.Resource["k8s.node.uid"]
				require.True(t, ok, "%s missing @resource.k8s.node.uid (node: %s)",
					metricName, r.Labels.Resource["k8s.node.name"])
				require.True(t, uid != "", "%s has empty @resource.k8s.node.uid", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestPodMetricLabels — cadvisor strict pod labels.
// Standard cluster has no device metrics, so only cadvisor section applies.
// ---------------------------------------------------------------------------

func TestPodMetricLabels(t *testing.T) {
	for _, metricName := range podScopedCadvisorNames() {
		t.Run(metricName+"/cadvisor_strict", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				_, hasPod := r.Labels.Resource["k8s.pod.name"]
				require.True(t, hasPod, "%s missing @resource.k8s.pod.name", metricName)
				_, hasNS := r.Labels.Resource["k8s.namespace.name"]
				require.True(t, hasNS, "%s missing @resource.k8s.namespace.name", metricName)
				_, hasNode := r.Labels.Resource["k8s.node.name"]
				require.True(t, hasNode, "%s missing @resource.k8s.node.name", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestContainerMetricLabels — container-scoped metrics must have container name.
// ---------------------------------------------------------------------------

func TestContainerMetricLabels(t *testing.T) {
	names := containerMetricNames()
	require.True(t, len(names) > 0, "No container-scoped metrics defined in test suite")
	for _, metricName := range names {
		t.Run(metricName, func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			hasContainer := 0
			for _, r := range results {
				if cn, ok := r.Labels.Resource["k8s.container.name"]; ok {
					require.True(t, cn != "", "%s has empty k8s.container.name", metricName)
					hasContainer++
				} else {
					_, hasPod := r.Labels.Resource["k8s.pod.name"]
					require.True(t, hasPod,
						"%s result without k8s.container.name also missing k8s.pod.name", metricName)
				}
			}
			require.True(t, hasContainer > 0, "%s has no results with k8s.container.name", metricName)
		})
	}
}

// ---------------------------------------------------------------------------
// TestLabelPreservation — datapoint labels not empty for all metrics.
// ---------------------------------------------------------------------------

func TestLabelPreservation(t *testing.T) {
	for _, metricName := range allMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				require.True(t, len(r.Labels.Datapoint) > 0, "%s has empty datapoint labels", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestMetricNamePreservation — metric_name matches query name.
// ---------------------------------------------------------------------------

func TestMetricNamePreservation(t *testing.T) {
	for _, metricName := range allMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				require.Equal(t, metricName, r.MetricName, "%s metric name mismatch", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestServiceLabels — service.name and service.instance.id for Prometheus-scraped
// metrics. The chart's service identity processor (chart 8.0.1 and later) sets
// service.instance.id to <namespace>.<pod>.<container> on container series, keeps
// the scrape target on series that name no pod (node-exporter), and sets none on
// pod series without a container (container_network_*). The apiserver pipeline
// does not run the processor, so its series keep the target too. service.name is
// the workload or the job name, so every series has one.
// ---------------------------------------------------------------------------

func TestServiceLabels(t *testing.T) {
	for _, metricName := range prometheusScrapedNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				res := r.Labels.Resource
				require.NotEmpty(t, res["service.name"], "%s missing @resource.service.name", metricName)
				got, has := res["service.instance.id"]
				want, ok := otelmetrics.ServiceInstanceID(res, true)
				if !ok {
					require.False(t, has, "%s series of pod %s without a container has @resource.service.instance.id %q",
						metricName, res["k8s.pod.name"], got)
					continue
				}
				require.Equal(t, want, got, "%s @resource.service.instance.id (node %s, pod %s)",
					metricName, res["k8s.node.name"], res["k8s.pod.name"])
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestNodeLabelEnrichment — k8s.node.label.* present, NFD labels dropped.
// ---------------------------------------------------------------------------

func TestNodeLabelEnrichment(t *testing.T) {
	expectedNodeLabels := []string{
		"k8s.node.label.kubernetes.io/os",
		"k8s.node.label.kubernetes.io/arch",
	}

	for _, metricName := range nodeLabelEnrichedNames() {
		t.Run(metricName+"/standard_labels", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				// Only check nodes belonging to this cluster's color group.
				// Attr-limit nodes (white) may have these labels dropped by design.
				color := r.Labels.Resource[nodeColorLabel]
				if _, known := nodeColorToInstanceTypes[color]; !known {
					continue
				}
				for _, label := range expectedNodeLabels {
					_, ok := r.Labels.Resource[label]
					require.True(t, ok,
						"%s missing @resource.%s on node %s",
						metricName, label, r.Labels.Resource["k8s.node.name"])
				}
			}
		})

		t.Run(metricName+"/nfd_labels_dropped", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				var nfdLabels []string
				for k := range r.Labels.Resource {
					if strings.Contains(k, "feature.node.kubernetes.io") {
						nfdLabels = append(nfdLabels, k)
					}
				}
				require.True(t, len(nfdLabels) == 0,
					"%s has NFD labels that should have been dropped: %v", metricName, nfdLabels)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestWorkloadLabels — standard cluster: node_exporter has no workload,
// cadvisor nginx-test has Deployment workload.
// ---------------------------------------------------------------------------

func TestWorkloadLabels(t *testing.T) {
	// Node-level: node_exporter metrics must NOT have workload labels.
	for _, metricName := range metricNames(nodeExporterMetrics) {
		t.Run(metricName+"/no_workload", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				_, hasName := r.Labels.Resource["k8s.workload.name"]
				require.True(t, !hasName,
					"%s node-level metric should not have k8s.workload.name but got: %s",
					metricName, r.Labels.Resource["k8s.workload.name"])
				_, hasType := r.Labels.Resource["k8s.workload.type"]
				require.True(t, !hasType,
					"%s node-level metric should not have k8s.workload.type but got: %s",
					metricName, r.Labels.Resource["k8s.workload.type"])
			}
		})
	}

	// Cadvisor: nginx-test is a Deployment.
	for _, metricName := range metricNames(cadvisorMetrics) {
		t.Run(metricName+"/cadvisor_nginx_workload", func(t *testing.T) {
			promql := fmt.Sprintf(`%s{"@resource.k8s.cluster.name"="%s","@resource.k8s.pod.name"=~"nginx-test.*"}`,
				metricName, cfg.ClusterName)
			results, err := client.QueryComplete(context.Background(), promql)
			require.NoError(t, err, "querying %s for nginx-test", metricName)
			require.True(t, len(results) > 0, "No %s results from nginx-test pods", metricName)
			for _, r := range results {
				require.Equal(t, "nginx-test", r.Labels.Resource["k8s.workload.name"],
					"%s nginx-test pod k8s.workload.name", metricName)
				require.Equal(t, "Deployment", r.Labels.Resource["k8s.workload.type"],
					"%s nginx-test pod k8s.workload.type", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestMetricTypeLabels — metric type metadata labels match expected types.
// ---------------------------------------------------------------------------

func TestMetricTypeLabels(t *testing.T) {
	for _, md := range allMetrics {
		if md.MetricType != "counter" {
			continue
		}
		t.Run(md.Name+"/counter_type", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), md.Name)
			require.NoError(t, err, "querying %s", md.Name)
			require.NotEmpty(t, results, "%s not available", md.Name)
			for _, r := range results {
				require.Equal(t, "Sum", r.Labels.Datapoint["__type__"], "%s __type__", md.Name)
				require.Equal(t, "true", r.Labels.Datapoint["__monotonicity__"], "%s __monotonicity__", md.Name)
				require.Equal(t, "cumulative", r.Labels.Datapoint["__temporality__"], "%s __temporality__", md.Name)
			}
		})
	}

	for _, md := range allMetrics {
		if md.MetricType != "gauge" {
			continue
		}
		t.Run(md.Name+"/gauge_type", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), md.Name)
			require.NoError(t, err, "querying %s", md.Name)
			require.NotEmpty(t, results, "%s not available", md.Name)
			for _, r := range results {
				require.Equal(t, "Gauge", r.Labels.Datapoint["__type__"], "%s __type__", md.Name)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestMetricUnitLabels — __unit__ metadata label matches expected unit.
// ---------------------------------------------------------------------------

func TestMetricUnitLabels(t *testing.T) {
	for _, md := range allMetrics {
		if md.Unit == "" {
			continue
		}
		t.Run(md.Name, func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), md.Name)
			require.NoError(t, err, "querying %s", md.Name)
			require.NotEmpty(t, results, "%s not available", md.Name)
			for _, r := range results {
				unit, ok := r.Labels.Datapoint["__unit__"]
				require.True(t, ok, "%s missing __unit__ datapoint label", md.Name)
				require.Equal(t, md.Unit, unit, "%s __unit__", md.Name)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestCustomNodeLabels — custom node label preserved on enriched metrics.
// Adapted for standard cluster: skips if the label doesn't exist.
// ---------------------------------------------------------------------------

func TestCustomNodeLabels(t *testing.T) {
	validColors := map[string]struct{}{
		"blue": {}, "green": {}, "red": {}, "yellow": {}, "white": {},
	}

	for _, metricName := range nodeLabelEnrichedNames() {
		t.Run(metricName+"/color_present", func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				color := r.Labels.Resource[nodeColorLabel]
				if color == "" {
					continue
				}
				_, valid := validColors[color]
				require.True(t, valid,
					"%s unexpected node color '%s' (node: %s)",
					metricName, color, r.Labels.Resource["k8s.node.name"])
			}
		})
	}

	// node_exporter metrics must include at least one result with color=blue.
	for _, metricName := range metricNames(nodeExporterMetrics) {
		t.Run(metricName+"/has_blue", func(t *testing.T) {
			promql := fmt.Sprintf(`%s{"@resource.k8s.cluster.name"="%s","@resource.%s"="blue"}`,
				metricName, cfg.ClusterName, nodeColorLabel)
			results, err := client.QueryComplete(context.Background(), promql)
			require.NoError(t, err, "querying %s with blue filter", metricName)
			require.True(t, len(results) > 0,
				"%s no results from standard nodes (color=blue)", metricName)
		})
	}
}

// ---------------------------------------------------------------------------
// TestCloudResourceId — cloud.resource_id set to EKS cluster ARN.
// ---------------------------------------------------------------------------

func TestCloudResourceId(t *testing.T) {
	expectedPrefix := "arn:aws:eks:"
	expectedSuffix := ":cluster/" + cfg.ClusterName

	for _, metricName := range allMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				arn, ok := r.Labels.Resource["cloud.resource_id"]
				require.True(t, ok, "%s missing @resource.cloud.resource_id", metricName)
				require.True(t, strings.HasPrefix(arn, expectedPrefix),
					"%s cloud.resource_id should start with %q, got %q", metricName, expectedPrefix, arn)
				require.True(t, strings.HasSuffix(arn, expectedSuffix),
					"%s cloud.resource_id should end with %q, got %q", metricName, expectedSuffix, arn)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestScrapeMetadataFiltered — scrape metadata metrics must NOT appear from
// filtered pipelines.
// ---------------------------------------------------------------------------

func TestScrapeMetadataFiltered(t *testing.T) {
	scrapeMetrics := []string{
		"scrape_duration_seconds",
		"scrape_samples_scraped",
		"scrape_samples_post_metric_relabeling",
		"scrape_series_added",
		"up",
	}

	filteredPipelines := map[string]bool{
		"cadvisor":           true,
		"apiserver":          true,
		"kube-state-metrics": true,
		"node-exporter":      true,
	}

	for _, metricName := range scrapeMetrics {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.GetUnfiltered(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			for _, r := range results {
				pipeline := r.Labels.Instrumentation["cloudwatch.pipeline"]
				if filteredPipelines[pipeline] {
					t.Errorf("%s should be filtered from %s pipeline but was present", metricName, pipeline)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Karpenter node labels. The instance labels are denied by karpenter.k8s.aws/instance-
// prefixes and keys, all but instance-tenancy, a launch property that is
// retained. The EKS Auto Mode copies are denied by eks.amazonaws.com/instance-;
// no retained key matches it. The three karpenter.sh/ keys are enumerated,
// because nodepool and capacity-type are retained in that domain.
// TestKarpenterInstanceLabelsRemoved covers the removal,
// TestKarpenterGroupingLabelsRetained covers the retention — a regression that
// widened either to a whole domain prefix fails the second, even where it passes the first.
//
// Both agents run the denylist, so the tests read the node agent's DaemonSet
// metrics and the cluster scraper's kube-state-metrics node metrics. They read the
// series of every Karpenter-managed node rather than the clusterHostTypes pin,
// because Karpenter picks the instance type of the node it launches.
// ---------------------------------------------------------------------------

// deniedNodeLabelPrefixes are the instance-label prefixes the denylist covers, except instanceTenancyLabel.
var deniedNodeLabelPrefixes = []string{
	"k8s.node.label.karpenter.k8s.aws/instance-",
	"k8s.node.label.eks.amazonaws.com/instance-",
}

// instanceTenancyLabel is the one retained instance label: tenancy is not derived from the instance type.
const instanceTenancyLabel = "k8s.node.label.karpenter.k8s.aws/instance-tenancy"

// deniedKarpenterNodeLabels are the karpenter.sh/ entries in unconditional_removal_keys.
var deniedKarpenterNodeLabels = []string{
	"k8s.node.label.karpenter.sh/do-not-sync-taints",
	"k8s.node.label.karpenter.sh/initialized",
	"k8s.node.label.karpenter.sh/registered",
}

// karpenterNodePoolLabel is set by Karpenter on every node it launches.
const karpenterNodePoolLabel = "k8s.node.label.karpenter.sh/nodepool"

// retainedKarpenterNodeLabels are set by Karpenter on every node it manages and
// must survive. capacity-reservation-* and placement-group-* are retained too,
// but Karpenter only sets those on nodes launched into a capacity reservation or
// a placement group, so they are not asserted here.
var retainedKarpenterNodeLabels = []string{
	karpenterNodePoolLabel,
	"k8s.node.label.karpenter.sh/capacity-type",
	"k8s.node.label.karpenter.k8s.aws/ec2nodeclass",
	instanceTenancyLabel,
}

// autoModeComputeTypeLabel is "auto" on the nodes EKS Auto Mode manages.
const autoModeComputeTypeLabel = "k8s.node.label.eks.amazonaws.com/compute-type"

// retainedAutoModeNodeLabels are the retained labels of an EKS Auto Mode node, which names
// its node class eks.amazonaws.com/nodeclass and sets no karpenter.k8s.aws/ labels.
var retainedAutoModeNodeLabels = []string{
	karpenterNodePoolLabel,
	"k8s.node.label.karpenter.sh/capacity-type",
	"k8s.node.label.eks.amazonaws.com/nodeclass",
	autoModeComputeTypeLabel,
}

// karpenterLabelMetricNames are the metrics of both agents that carry node labels.
func karpenterLabelMetricNames() []string {
	return append(append([]string{}, nodeLabelEnrichedNames()...), ksmNodeBucket...)
}

// podLabelMetricNames are the metrics of both agents that carry pod labels. Node-scoped
// metrics have no pod, so they never carry k8s.pod.label.* — see TestNodeExporterNoPodLabels.
func podLabelMetricNames() []string {
	names := append(append([]string{}, podMetricNames()...), ksmPodBucket...)
	return append(names, ksmContainerBucket...)
}

// allNodeSeries returns every series of a metric in this cluster, on every node, from the
// read that the suite's other every-series checks share.
func allNodeSeries(t *testing.T, metricName string) []otelmetrics.MetricResult {
	t.Helper()
	results, err := allNodesCache.Get(context.Background(), metricName)
	require.NoError(t, err, "querying %s", metricName)
	require.NotEmpty(t, results, "%s not available", metricName)
	return results
}

// karpenterNodeSeries returns the series of the nodes that carry karpenterNodePoolLabel,
// on every instance type. The filter also keeps the result under the endpoint's
// per-query series limit on a large cluster.
//
// This suite targets a cluster that runs Karpenter, so both tests assert rather
// than skip when they find none: a silent skip is how a regression that stripped
// every karpenter.* attribute, or a read that missed the Karpenter node, would
// hide, and a loud failure on a cluster without Karpenter is the safer of the two
// mistakes.
func karpenterNodeSeries(t *testing.T, metricName string) []otelmetrics.MetricResult {
	t.Helper()
	results, err := queryCache.GetWithFilter(context.Background(), metricName,
		map[string]string{"~@resource." + karpenterNodePoolLabel: ".+"})
	require.NoError(t, err, "querying %s", metricName)
	require.NotEmpty(t, results,
		"%s has no series of a node with @resource.%s. Either the cluster does not run "+
			"Karpenter, or every karpenter.* attribute was stripped — which is what happens "+
			"if the denylist widens to the karpenter.k8s.aws/ and karpenter.sh/ domain "+
			"prefixes", metricName, karpenterNodePoolLabel)
	return results
}

func deniedKarpenterNodeLabel(key string) bool {
	if key == instanceTenancyLabel {
		return false
	}
	for _, k := range deniedKarpenterNodeLabels {
		if key == k {
			return true
		}
	}
	for _, p := range deniedNodeLabelPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

func TestKarpenterInstanceLabelsRemoved(t *testing.T) {
	for _, metricName := range karpenterLabelMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			for _, r := range karpenterNodeSeries(t, metricName) {
				for key := range r.Labels.Resource {
					require.False(t, deniedKarpenterNodeLabel(key),
						"%s still carries denied Karpenter label @resource.%s on node %s",
						metricName, key, r.Labels.Resource["k8s.node.name"])
				}
			}
		})
	}
}

func TestKarpenterGroupingLabelsRetained(t *testing.T) {
	for _, metricName := range karpenterLabelMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			// Karpenter and EKS Auto Mode nodes carry different labels, so each kind
			// is checked against its own list, and a kind with no nodes is skipped.
			var karpenter, autoMode []otelmetrics.MetricResult
			for _, r := range karpenterNodeSeries(t, metricName) {
				if r.Labels.Resource[autoModeComputeTypeLabel] == "auto" {
					autoMode = append(autoMode, r)
				} else {
					karpenter = append(karpenter, r)
				}
			}

			// Only managed nodes carry these. A cluster can mix managed nodes with
			// a static node group, so require at least one node with each key
			// rather than every node.
			for _, kind := range []struct {
				name    string
				results []otelmetrics.MetricResult
				keys    []string
			}{
				{"Karpenter", karpenter, retainedKarpenterNodeLabels},
				{"EKS Auto Mode", autoMode, retainedAutoModeNodeLabels},
			} {
				if len(kind.results) == 0 {
					continue
				}
				for _, key := range kind.keys {
					found := false
					for _, r := range kind.results {
						if _, present := r.Labels.Resource[key]; present {
							found = true
							break
						}
					}
					require.True(t, found,
						"%s has no @resource.%s on any %s node — a retained grouping label was dropped, "+
							"which happens if the denylist widens to the karpenter.k8s.aws/, karpenter.sh/ "+
							"or eks.amazonaws.com/ domain prefix", metricName, key, kind.name)
				}
			}
		})
	}
}

// deniedCounterpartNodeAndPodLabels are the two pod-side topology counterparts of node
// labels the denylist already removed, plus pod-template-generation from the
// controller-revision family. All are resource-level.
var deniedCounterpartNodeAndPodLabels = []string{
	"k8s.pod.label.topology.kubernetes.io/region",
	"k8s.pod.label.topology.kubernetes.io/zone",
	"k8s.pod.label.pod-template-generation",
}

// TestPodLabelCounterpartsRemoved asserts none of the three counterpart keys reach resource
// scope on the pod metrics of either agent. The node forms of four of them were already
// denied, so a datapoint carrying the pod form is the duplicate this change removes.
func TestPodLabelCounterpartsRemoved(t *testing.T) {
	for _, metricName := range podLabelMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results := allNodeSeries(t, metricName)
			for _, r := range results {
				for _, key := range deniedCounterpartNodeAndPodLabels {
					_, present := r.Labels.Resource[key]
					require.False(t, present,
						"%s still carries denied label @resource.%s on node %s",
						metricName, key, r.Labels.Resource["k8s.node.name"])
				}
			}
		})
	}
}

// TestPodLabelsStillEnriched guards against the denylist being widened to the
// k8s.pod.label. prefix, which would strip every pod label rather than these three. It
// requires at least one pod label to survive somewhere in the result set, so a prefix
// regression fails here instead of passing both this file's removal assertions. It
// reads the same metrics as TestPodLabelCounterpartsRemoved.
func TestPodLabelsStillEnriched(t *testing.T) {
	for _, metricName := range podLabelMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results := allNodeSeries(t, metricName)

			denied := map[string]bool{}
			for _, k := range deniedCounterpartNodeAndPodLabels {
				denied[k] = true
			}
			for _, r := range results {
				for k := range r.Labels.Resource {
					if strings.HasPrefix(k, "k8s.pod.label.") && !denied[k] {
						return // a pod label other than the denied ones survived
					}
				}
			}
			t.Fatalf("%s carries no k8s.pod.label.* attribute other than the denied keys; "+
				"the denylist may have been widened to the k8s.pod.label. prefix", metricName)
		})
	}
}

// ---------------------------------------------------------------------------
// TestDeprecatedSemconvAttributesRemoved — the deprecated semconv attributes go,
// their current-spelling twins stay. url.scheme is asserted present on purpose:
// karpenter/keda used to delete it and keep http.scheme, which was backwards.
// The checks live in util/otelmetrics so the gpu, neuron, ebs_csi, lis_csi,
// karpenter and keda suites assert the same rule on their own pipelines.
// ---------------------------------------------------------------------------

func TestDeprecatedSemconvAttributesRemoved(t *testing.T) {
	names := prometheusScrapedNames()
	names = append(names, metricNames(allKSMMetricDefs)...)

	for _, metricName := range names {
		t.Run(metricName, func(t *testing.T) {
			results, err := allNodesCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			require.NoError(t, otelmetrics.CheckDeprecatedSemconvRemoved(metricName, results))
			require.NoError(t, otelmetrics.CheckCurrentSemconvPresent(metricName, results))
		})
	}
}

// ---------------------------------------------------------------------------
// TestRawLabelsOnlyAtDatapointScope — the raw Prometheus labels must exist only at
// datapoint scope, not at resource scope too. The datapoint side is covered by
// TestCadvisorHasRawPromotedKeys and the TestKSM_*_HasRaw*Label family.
// ---------------------------------------------------------------------------

func TestRawLabelsOnlyAtDatapointScope(t *testing.T) {
	cases := []struct {
		pipeline string
		names    []string
		rawKeys  []string
	}{
		{
			pipeline: "cadvisor",
			names:    cadvisorMetricNamesList,
			rawKeys:  []string{"pod", "namespace", "container"},
		},
		{
			pipeline: "kube-state-metrics",
			names:    metricNames(allKSMMetricDefs),
			rawKeys: []string{
				"pod", "namespace", "node", "uid", "container",
				"owner_name", "owner_kind", "deployment", "daemonset",
				"statefulset", "replicaset", "job_name", "cronjob",
			},
		},
	}

	for _, c := range cases {
		c := c
		for _, metricName := range c.names {
			t.Run(c.pipeline+"/"+metricName, func(t *testing.T) {
				results, err := allNodesCache.Get(context.Background(), metricName)
				require.NoError(t, err, "querying %s", metricName)
				require.NotEmpty(t, results, "%s not available", metricName)
				require.NoError(t, otelmetrics.CheckRawLabelsNotAtResourceScope(metricName, results, c.rawKeys))
			})
		}
	}
}
