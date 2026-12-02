//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package standard

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const scopeKubeletstats = "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/kubeletstatsreceiver"

var kubeletstatsMetricNamesList = metricNames(kubeletstatsMetrics)

// regionFromZone derives a GCP region from a zone name (e.g. "us-east1-c" -> "us-east1"), using GCP's
// <region>-<letter> zone-naming convention. Used to compute the expected region from env.GCPZone (the
// test's own -gcpZone flag) to compare against cloud.region or cloud.availability_zone as read back from
// a metric -- which one of those two is actually present differs by cluster type and pipeline (see
// TestCloudRegionPresent in host_validation_test.go for the confirmed split).
func regionFromZone(zone string) string {
	idx := strings.LastIndex(zone, "-")
	if idx == -1 {
		return zone
	}
	return zone[:idx]
}

func TestKubeletstatsMetricExistence(t *testing.T) {
	for _, metricName := range kubeletstatsMetricNamesList {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
		})
	}
}

func TestKubeletstatsInstrumentationSource(t *testing.T) {
	for _, metricName := range kubeletstatsMetricNamesList {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				name, ok := r.Labels.Instrumentation["@name"]
				require.True(t, ok, "%s missing @instrumentation.@name", metricName)
				require.Equal(t, scopeKubeletstats, name,
					"%s instrumentation name", metricName)
			}
		})
	}
}

func TestKubeletstatsClusterIdentity(t *testing.T) {
	for _, metricName := range kubeletstatsMetricNamesList {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				require.Equal(t, cfg.ClusterName, r.Labels.Resource["k8s.cluster.name"],
					"%s cluster name", metricName)
			}
		})
	}
}

func TestKubeletstatsNodeName(t *testing.T) {
	for _, metricName := range kubeletstatsMetricNamesList {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				node, ok := r.Labels.Resource["k8s.node.name"]
				require.True(t, ok, "%s missing @resource.k8s.node.name", metricName)
				require.True(t, node != "", "%s has empty @resource.k8s.node.name", metricName)
			}
		})
	}
}

func TestKubeletstatsPodName(t *testing.T) {
	var podAndContainerMetrics []string
	podAndContainerMetrics = append(podAndContainerMetrics, metricNames(kubeletstatsPodMetrics)...)
	podAndContainerMetrics = append(podAndContainerMetrics, metricNames(kubeletstatsContainerMetrics)...)
	for _, metricName := range podAndContainerMetrics {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				pod, ok := r.Labels.Resource["k8s.pod.name"]
				require.True(t, ok, "%s missing @resource.k8s.pod.name", metricName)
				require.True(t, pod != "", "%s has empty @resource.k8s.pod.name", metricName)
			}
		})
	}
}

func TestKubeletstatsNamespace(t *testing.T) {
	var podAndContainerMetrics []string
	podAndContainerMetrics = append(podAndContainerMetrics, metricNames(kubeletstatsPodMetrics)...)
	podAndContainerMetrics = append(podAndContainerMetrics, metricNames(kubeletstatsContainerMetrics)...)
	for _, metricName := range podAndContainerMetrics {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				ns, ok := r.Labels.Resource["k8s.namespace.name"]
				require.True(t, ok, "%s missing @resource.k8s.namespace.name", metricName)
				require.True(t, ns != "", "%s has empty @resource.k8s.namespace.name", metricName)
			}
		})
	}
}

func TestKubeletstatsContainerName(t *testing.T) {
	for _, md := range kubeletstatsContainerMetrics {
		t.Run(md.Name, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), md.Name)
			require.NoError(t, err, "querying %s", md.Name)
			require.NotEmpty(t, results, "%s not available", md.Name)
			hasContainer := 0
			for _, r := range results {
				if cn, ok := r.Labels.Resource["k8s.container.name"]; ok {
					require.True(t, cn != "", "%s has empty k8s.container.name", md.Name)
					hasContainer++
				}
			}
			require.True(t, hasContainer > 0,
				"%s has no results with k8s.container.name", md.Name)
		})
	}
}

// TestKubeletstatsCloudDetection is the GCP version of the EKS test, which asserts cloud.provider=aws, a
// region, and a 12-digit AWS account ID. On GKE the node agent reports provider gcp, platform
// gcp_kubernetes_engine, and the GCP project as the account ID -- the same gcp resourcedetection block
// ksm_test.go's cloud-detection checks assert for KSM, but here on the node-agent pipeline rather than
// the cluster-scraper one. The /region subtest is EKS's unmodified hard check (cloud.region must be
// present and non-empty); a raw CloudWatch label dump (kube_node_info, 2026-11-24) suggests it is absent
// from this pipeline too, so this is expected to fail -- that finding is reportable, not something to
// route around by dropping the check.
func TestKubeletstatsCloudDetection(t *testing.T) {
	for _, metricName := range kubeletstatsMetricNamesList {
		t.Run(metricName+"/provider", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				require.Equal(t, "gcp", r.Labels.Resource["cloud.provider"], "%s cloud.provider", metricName)
			}
		})
		t.Run(metricName+"/platform", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				require.Equal(t, "gcp_kubernetes_engine", r.Labels.Resource["cloud.platform"], "%s cloud.platform", metricName)
			}
		})
		// This cluster is regional (google_container_cluster.cwagent's own comment in
		// terraform/gcp/gke/main.tf), and the gcp resourcedetection provider is confirmed, from the
		// agent's own log ("detected resource information", internal/resourcedetection.go:209, run
		// 46917238956, 2026-12-02), to set a real cloud.region on this pipeline for a regional cluster --
		// so this reads it directly, rather than deriving it from cloud.availability_zone (which the same
		// log confirms this pipeline does NOT set on a regional cluster -- see TestCloudRegionPresent in
		// host_validation_test.go for the zonal-cluster case, where it's the reverse). Adapted at the
		// user's explicit direction, not an autonomous substitution.
		t.Run(metricName+"/region", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			expectedRegion := regionFromZone(env.GCPZone)
			for _, r := range results {
				region, ok := r.Labels.Resource["cloud.region"]
				require.True(t, ok, "%s missing @resource.cloud.region", metricName)
				require.Equal(t, expectedRegion, region, "%s cloud.region", metricName)
			}
		})
		t.Run(metricName+"/account_id", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				require.Equal(t, env.GCPProject, r.Labels.Resource["cloud.account.id"], "%s cloud.account.id", metricName)
			}
		})
	}
}

// TestKubeletstatsHostDetection is the GCP version of the EKS test, which asserts an EC2 host.id ("i-..."),
// a host.name and a host.type. The gcp resourcedetection block on the node-agent pipeline enables host.id
// and host.name (unlike the cluster-scraper's KSM pipeline, which disables both), so those two assert the
// same way as on AKS. There is no GCP equivalent of host.type/azure.vm.size: the gcp detector has no
// machine-type attribute at all, so that sub-test stays skipped until the chart exposes one.
func TestKubeletstatsHostDetection(t *testing.T) {
	for _, metricName := range kubeletstatsMetricNamesList {
		t.Run(metricName+"/host_id", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				require.NotEmpty(t, r.Labels.Resource["host.id"], "%s missing @resource.host.id", metricName)
			}
		})
		t.Run(metricName+"/host_name", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				require.NotEmpty(t, r.Labels.Resource["host.name"], "%s missing @resource.host.name", metricName)
				require.Equal(t, r.Labels.Resource["k8s.node.name"], r.Labels.Resource["host.name"],
					"%s host.name should equal k8s.node.name", metricName)
			}
		})
		// host.type is confirmed absent on every GCP pipeline, not just this one (no gcp resourcedetection
		// equivalent of azure.vm.size exists at all) -- skipped at the user's explicit direction, not an
		// autonomous substitution. host_id/host_name above stay as EKS's hard, unmodified checks since both
		// are confirmed present and correct on this pipeline.
		t.Run(metricName+"/host_type", func(t *testing.T) {
			t.Skip("GKE: host.type has no gcp resourcedetection equivalent; confirmed absent on every pipeline, not just this one")
		})
	}
}

func TestKubeletstatsExpectedLabels(t *testing.T) {
	for _, md := range kubeletstatsMetrics {
		if len(md.ExpectedLabels) == 0 {
			continue
		}
		t.Run(md.Name, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), md.Name)
			require.NoError(t, err, "querying %s", md.Name)
			require.NotEmpty(t, results, "%s not available", md.Name)
			for _, r := range results {
				for _, label := range md.ExpectedLabels {
					_, ok := r.Labels.Datapoint[label]
					require.True(t, ok, "%s missing expected label '%s' (node: %s, zone: %s, pod: %s)",
						md.Name, label,
						r.Labels.Resource["k8s.node.name"],
						r.Labels.Resource["cloud.availability_zone"],
						r.Labels.Resource["k8s.pod.name"])
				}
			}
		})
	}
}

func TestKubeletstatsUnitValidation(t *testing.T) {
	for _, md := range kubeletstatsMetrics {
		if md.Unit == "" {
			continue
		}
		t.Run(md.Name, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), md.Name)
			require.NoError(t, err, "querying %s", md.Name)
			require.NotEmpty(t, results, "%s not available", md.Name)
			for _, r := range results {
				unit, ok := r.Labels.Datapoint["__unit__"]
				require.True(t, ok, "%s missing __unit__ label", md.Name)
				require.Equal(t, md.Unit, unit, "%s unit", md.Name)
			}
		})
	}
}

// TestKubeletstatsNodeGroupCoverage is the GKE version of the EKS node-group check, which filters by EC2
// host.type. The standard suite's single node pool is GKE's implicit default: since
// google_container_cluster.cwagent sets no explicit node pool name, GKE names it "default-pool" and its
// nodes "gke-<cluster-name>-default-pool-<hash>-<id>" -- unlike AKS, where the pool's own name ("default")
// is a literal prefix, so this checks for the substring rather than a prefix.
func TestKubeletstatsNodeGroupCoverage(t *testing.T) {
	t.Run("default-pool", func(t *testing.T) {
		results, err := queryCache.Get(context.Background(), "k8s.node.cpu.usage")
		require.NoError(t, err, "querying k8s.node.cpu.usage")
		found := 0
		for _, r := range results {
			if strings.Contains(r.Labels.Resource["k8s.node.name"], "default-pool") {
				found++
			}
		}
		require.True(t, found > 0,
			"kubeletstats missing from default-pool nodes - kubeletstatsreceiver not scraping?")
	})
}

// TestKubeletstatsNodeNetworkIOProbe is a GKE-only diagnostic, same idea as the one AKS ran (and then
// removed once confirmed, commit 6c343797): the EKS suite leaves k8s.node.network.io out of
// kubeletstatsNodeMetrics because kubelet on AL2023 doesn't emit it, but AKS's kubelet (1.36) does. GKE's
// is unconfirmed either way. This logs whether it shows up and never fails; once a real run answers it,
// either move the metric into kubeletstatsNodeMetrics (metrics_test.go) and delete this probe, or delete
// just this probe if it stays absent like EKS.
func TestKubeletstatsNodeNetworkIOProbe(t *testing.T) {
	results, err := queryCache.Get(context.Background(), "k8s.node.network.io")
	if err != nil {
		t.Logf("k8s.node.network.io query error: %v", err)
		return
	}
	t.Logf("k8s.node.network.io series on GKE: %d (0 means kubelet does not emit it here, as on EKS AL2023)", len(results))
}
