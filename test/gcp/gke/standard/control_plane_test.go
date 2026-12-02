//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package standard

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// TestControlPlaneInstrumentation — instrumentation source for control plane metrics.
// ---------------------------------------------------------------------------

func TestControlPlaneInstrumentation(t *testing.T) {
	for _, metricName := range metricNames(controlPlaneMetrics) {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (control plane not scraped?)", metricName)
			for _, r := range results {
				name, ok := r.Labels.Instrumentation["@name"]
				require.True(t, ok, "%s missing @instrumentation.@name", metricName)
				require.Equal(t, scopePrometheus, name, "%s instrumentation name", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestAPIServerComponentLabel — apiserver metrics must have k8s.component.name=apiserver.
// ---------------------------------------------------------------------------

func TestAPIServerComponentLabel(t *testing.T) {
	for _, metricName := range metricNames(controlPlaneMetrics) {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (apiserver not scraped?)", metricName)
			for _, r := range results {
				comp, ok := r.Labels.Resource["k8s.component.name"]
				require.True(t, ok, "%s missing @resource.k8s.component.name", metricName)
				require.Equal(t, "apiserver", comp, "%s k8s.component.name", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestControlPlaneExpectedLabels — expected datapoint labels present.
// ---------------------------------------------------------------------------

func TestControlPlaneExpectedLabels(t *testing.T) {
	for _, md := range controlPlaneMetrics {
		if len(md.ExpectedLabels) == 0 {
			continue
		}
		for _, label := range md.ExpectedLabels {
			t.Run(md.Name+"/"+label, func(t *testing.T) {
				results, err := queryCache.Get(context.Background(), md.Name)
				require.NoError(t, err, "querying %s", md.Name)
				require.NotEmpty(t, results, "%s not available (control plane not scraped?)", md.Name)
				for _, r := range results {
					_, ok := r.Labels.Datapoint[label]
					require.True(t, ok, "%s missing expected label '%s'", md.Name, label)
				}
			})
		}
	}
}

// ---------------------------------------------------------------------------
// TestControlPlaneClusterIdentity — @resource.k8s.cluster.name present.
// ---------------------------------------------------------------------------

func TestControlPlaneClusterIdentity(t *testing.T) {
	for _, metricName := range metricNames(controlPlaneMetrics) {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (control plane not scraped?)", metricName)
			for _, r := range results {
				require.Equal(t, cfg.ClusterName, r.Labels.Resource["k8s.cluster.name"],
					"%s cluster name", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestControlPlaneCloudDetection — cloud.* from resourcedetection.
// ---------------------------------------------------------------------------

func TestControlPlaneCloudDetection(t *testing.T) {
	// GCP version of the EKS test, which asserts cloud.provider=aws, a region and a 12-digit AWS account ID.
	// On GKE: provider gcp, platform gcp_kubernetes_engine, and the GCP project as the account ID -- same
	// gcp resourcedetection block as kubeletstats_test.go's TestKubeletstatsCloudDetection. The /region
	// subtest reads cloud.region directly: this cluster is regional (google_container_cluster.cwagent's
	// own comment in terraform/gcp/gke/main.tf), and the gcp resourcedetection provider is confirmed, from
	// the agent's own log ("detected resource information", internal/resourcedetection.go:209, run
	// 46917238956, 2026-12-02), to set a real cloud.region on this pipeline for a regional cluster --
	// cloud.availability_zone is NOT set on this same pipeline for a regional cluster (confirmed absent in
	// that same log), the reverse of a zonal cluster, where this pipeline has availability_zone but not
	// region (see TestCloudRegionPresent in host_validation_test.go). Adapted at the user's explicit
	// direction, not an autonomous substitution.
	for _, metricName := range metricNames(controlPlaneMetrics) {
		t.Run(metricName+"/provider", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (control plane not scraped?)", metricName)
			for _, r := range results {
				require.Equal(t, "gcp", r.Labels.Resource["cloud.provider"], "%s cloud.provider", metricName)
			}
		})
		t.Run(metricName+"/platform", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (control plane not scraped?)", metricName)
			for _, r := range results {
				require.Equal(t, "gcp_kubernetes_engine", r.Labels.Resource["cloud.platform"], "%s cloud.platform", metricName)
			}
		})
		t.Run(metricName+"/region", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (control plane not scraped?)", metricName)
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
			require.NotEmpty(t, results, "%s not available (control plane not scraped?)", metricName)
			for _, r := range results {
				require.Equal(t, env.GCPProject, r.Labels.Resource["cloud.account.id"], "%s cloud.account.id", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestControlPlaneInstrumentationVersion — @instrumentation.@version present.
// ---------------------------------------------------------------------------

func TestControlPlaneInstrumentationVersion(t *testing.T) {
	for _, metricName := range metricNames(controlPlaneMetrics) {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (control plane not scraped?)", metricName)
			for _, r := range results {
				version, ok := r.Labels.Instrumentation["@version"]
				require.True(t, ok, "%s missing @instrumentation.@version", metricName)
				require.True(t, version != "", "%s has empty @instrumentation.@version", metricName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestControlPlaneNoNodeLabels — must NOT have k8s.node.name or k8s.node.uid.
// ---------------------------------------------------------------------------

func TestControlPlaneNoNodeLabels(t *testing.T) {
	for _, metricName := range metricNames(controlPlaneMetrics) {
		t.Run(metricName+"/no_node_name", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (control plane not scraped?)", metricName)
			for _, r := range results {
				_, hasNode := r.Labels.Resource["k8s.node.name"]
				require.True(t, !hasNode,
					"%s control plane metric should not have k8s.node.name but got: %s",
					metricName, r.Labels.Resource["k8s.node.name"])
			}
		})
		t.Run(metricName+"/no_node_uid", func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available (control plane not scraped?)", metricName)
			for _, r := range results {
				_, hasUID := r.Labels.Resource["k8s.node.uid"]
				require.True(t, !hasUID,
					"%s control plane metric should not have k8s.node.uid but got: %s",
					metricName, r.Labels.Resource["k8s.node.uid"])
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestControlPlaneSingleInstance — GKE's managed control plane exposes one API server endpoint, not
// one per node, unlike EKS's self-managed one (>= 2 distinct instances). Renamed and rewritten from
// EKS's TestControlPlaneMultipleInstances to check GKE's actual, confirmed behavior instead of EKS's:
// a real run (46823376128, 2026-12-02, cluster cwa-gke-integ-a29853a18c6219d9) showed every series
// sharing exactly one service.instance.id, the same single-endpoint behavior already confirmed on AKS.
// Renamed and rewritten at the user's explicit direction, not an autonomous substitution.
// ---------------------------------------------------------------------------

func TestControlPlaneSingleInstance(t *testing.T) {
	metricName := "apiserver_current_inflight_requests"
	results, err := queryCache.Get(context.Background(), metricName)
	require.NoError(t, err, "querying %s", metricName)
	require.NotEmpty(t, results, "%s not available (apiserver not scraped?)", metricName)

	instances := make(map[string]struct{})
	for _, r := range results {
		if v, ok := r.Labels.Resource["service.instance.id"]; ok && v != "" {
			instances[v] = struct{}{}
		}
	}

	keys := make([]string, 0, len(instances))
	for k := range instances {
		keys = append(keys, k)
	}
	t.Logf("found %d results from %d distinct API server instance(s): %v",
		len(results), len(instances), keys)

	require.Len(t, instances, 1,
		"expected metrics from exactly 1 API server instance (GKE's managed control plane), got %d: %v",
		len(instances), keys)
}
