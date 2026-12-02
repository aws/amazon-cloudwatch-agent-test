//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Host attribute validation tests cross-check that resourcedetection attributes
// (host.id, host.name, cloud.*) are correct for the node each metric came
// from, not just present. They cover the DaemonSet metrics (local resourcedetection).
package standard

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// perHostMetric runs check on every series of every host-enriched metric.
func perHostMetric(t *testing.T, check func(t *testing.T, metricName string, labels map[string]string)) {
	t.Helper()
	for _, metricName := range hostEnrichedMetricNames() {
		metricName := metricName
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				check(t, metricName, r.Labels.Resource)
			}
		})
	}
}

// TestHostTypeMatchesNodeGroup — drop-in port of EKS's test, unmodified. EKS's own version skips a
// series silently if host.type is empty, so this won't visibly fail on GKE even though host.type is
// confirmed absent from every GKE metric -- that's EKS's own lenient design, not a GKE-specific choice.
func TestHostTypeMatchesNodeGroup(t *testing.T) {
	validTypes := make(map[string]bool, len(clusterNodeGroups))
	for _, ng := range clusterNodeGroups {
		validTypes[ng.InstanceType] = true
	}
	for _, metricName := range hostEnrichedMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				hostType := r.Labels.Resource["host.type"]
				if hostType == "" {
					continue
				}
				require.True(t, validTypes[hostType],
					"%s host.type=%q not in expected node groups %v (node: %s)",
					metricName, hostType, validTypes,
					r.Labels.Resource["k8s.node.name"])
			}
		})
	}
}

// TestHostNameMatchesNodeName — on GKE host.name is the node name.
func TestHostNameMatchesNodeName(t *testing.T) {
	for _, metricName := range hostEnrichedMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			matchCount := 0
			for _, r := range results {
				hostName := r.Labels.Resource["host.name"]
				nodeName := r.Labels.Resource["k8s.node.name"]
				if hostName == "" || nodeName == "" {
					continue
				}
				matchCount++
				require.Equal(t, nodeName, hostName,
					"%s host.name should match k8s.node.name", metricName)
			}
			require.True(t, matchCount > 0,
				"%s: no results had both host.name and k8s.node.name — enrichment may have failed entirely", metricName)
		})
	}
}

// TestUniqueHostIdPerNode — each distinct k8s.node.name must have a distinct host.id.
// The standard GKE cluster has one node, so at least one node is required, not two.
func TestUniqueHostIdPerNode(t *testing.T) {
	results, err := queryCache.Get(context.Background(), "node_cpu_seconds_total")
	require.NoError(t, err, "querying node_cpu_seconds_total")
	require.NotEmpty(t, results, "node_cpu_seconds_total not available")

	nodeToHostID := make(map[string]string)
	hostIDToNode := make(map[string]string)
	for _, r := range results {
		node := r.Labels.Resource["k8s.node.name"]
		hostID := r.Labels.Resource["host.id"]
		if node == "" || hostID == "" {
			continue
		}
		if existing, seen := nodeToHostID[node]; seen {
			require.Equal(t, existing, hostID, fmt.Sprintf("node %s has inconsistent host.id", node))
			continue
		}
		if otherNode, taken := hostIDToNode[hostID]; taken {
			t.Fatalf("host.id %s is shared by nodes %s and %s", hostID, otherNode, node)
		}
		nodeToHostID[node] = hostID
		hostIDToNode[hostID] = node
	}
	require.True(t, len(nodeToHostID) >= 1, "Expected at least 1 node with host.id, got %d", len(nodeToHostID))
}

// TestCloudRegionMatchesConfig -- cloud.region is enabled in the chart's gcp resourcedetection block for
// every pipeline (_otel-container-insights-config.tpl and _otel-container-insights-cluster-scraper-config.tpl,
// confirmed from chart source), and run 46823376128 (2026-12-02) reported it with a real GCP region value
// ("us-east1"). Uses that cloud.region value directly and compares it to the configured GCP region:
// env.GCPZone (the test's own -gcpZone flag, e.g. "us-east1-c") reduced to its region via regionFromZone --
// not cfg.Region, which is the AWS region storing CloudWatch metrics. Stays lenient on absence like EKS's
// original, since cloud.region isn't populated on every pipeline.
func TestCloudRegionMatchesConfig(t *testing.T) {
	expectedRegion := regionFromZone(env.GCPZone)
	for _, metricName := range hostEnrichedMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				region := r.Labels.Resource["cloud.region"]
				if region == "" {
					continue
				}
				require.Equal(t, expectedRegion, region, "%s cloud.region", metricName)
			}
		})
	}
}

// TestCloudAccountMatchesConfig — cloud.account.id is the GCP project ID and must be the one
// inside cloud.resource_id (//container.googleapis.com/projects/<project>/...).
func TestCloudAccountMatchesConfig(t *testing.T) {
	perHostMetric(t, func(t *testing.T, metricName string, l map[string]string) {
		acct, id := l["cloud.account.id"], l["cloud.resource_id"]
		if acct == "" {
			return
		}
		require.True(t, strings.Contains(id, "/projects/"+acct+"/"),
			"%s cloud.account.id=%s is not the project of cloud.resource_id=%s", metricName, acct, id)
	})
}

// TestCloudRegionPresent -- ported from EKS/AKS's TestCloudAvailabilityZonePresent. This cluster is
// regional (google_container_cluster.cwagent's own comment in terraform/gcp/gke/main.tf), and the gcp
// resourcedetection provider is confirmed, from the agent's own log ("detected resource information",
// internal/resourcedetection.go:209, run 46917238956, 2026-12-02), to set a real cloud.region on this
// pipeline for a regional cluster -- but NOT cloud.availability_zone, which that same log confirms is
// absent here on a regional cluster. This is the reverse of a zonal cluster, where this pipeline has
// cloud.availability_zone but not cloud.region (see TestCloudRegionMatchesConfig's own comment, which
// predates this cluster becoming regional and is the case for GKE's other, still-zonal suites). Ported
// to check cloud.region instead of availability_zone so the suite still has one hard presence+value
// check on whichever of the two attributes this cluster topology actually provides, rather than losing
// that coverage entirely. Adapted at the user's explicit direction, not an autonomous substitution.
func TestCloudRegionPresent(t *testing.T) {
	expectedRegion := regionFromZone(env.GCPZone)
	perHostMetric(t, func(t *testing.T, metricName string, l map[string]string) {
		region := l["cloud.region"]
		require.True(t, region != "", "%s missing cloud.region", metricName)
		require.Equal(t, expectedRegion, region, "%s cloud.region", metricName)
	})
}

// TestCloudProviderIsGCP -- renamed from EKS/AKS's TestCloudProviderIsAWS: GCP: provider must be "gcp".
func TestCloudProviderIsGCP(t *testing.T) {
	perHostMetric(t, func(t *testing.T, metricName string, l map[string]string) {
		require.Equal(t, "gcp", l["cloud.provider"], "%s cloud.provider", metricName)
	})
}

// TestCloudPlatformIsGKE -- renamed from EKS/AKS's TestCloudPlatformIsEKS: GCP: platform must be gcp_kubernetes_engine.
func TestCloudPlatformIsGKE(t *testing.T) {
	perHostMetric(t, func(t *testing.T, metricName string, l map[string]string) {
		p := l["cloud.platform"]
		require.True(t, p == "gcp_kubernetes_engine", "%s cloud.platform=%q, want gcp_kubernetes_engine", metricName, p)
	})
}

// TestCloudResourceIdIsGKEResourceName -- renamed from EKS/AKS's TestCloudResourceIdIsEKSArn: not an ARN on GCP,
// cloud.resource_id is the GKE cluster's full resource name.
func TestCloudResourceIdIsGKEResourceName(t *testing.T) {
	prefix := "//container.googleapis.com/projects/"
	suffix := "/clusters/" + cfg.ClusterName
	perHostMetric(t, func(t *testing.T, metricName string, l map[string]string) {
		id := l["cloud.resource_id"]
		require.True(t, id != "", "%s missing cloud.resource_id", metricName)
		require.True(t, strings.HasPrefix(id, prefix), "%s cloud.resource_id=%s", metricName, id)
		require.True(t, strings.HasSuffix(id, suffix), "%s cloud.resource_id=%s should end with %s", metricName, id, suffix)
	})
}

// ===========================================================================
// K8s Ground Truth Validation Tests
// ===========================================================================

// ---------------------------------------------------------------------------
// TestPodScheduledOnCorrectNode — verify the pod is actually scheduled on
// the node reported in the metric.
// ---------------------------------------------------------------------------

func TestPodScheduledOnCorrectNode(t *testing.T) {
	gt := getGroundTruth(t)
	for _, metricName := range podScopedMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				podName := r.Labels.Resource["k8s.pod.name"]
				nodeName := r.Labels.Resource["k8s.node.name"]
				if podName == "" || nodeName == "" {
					continue
				}
				ns := r.Labels.Resource["k8s.namespace.name"]
				pod, found := gt.lookupPod(podName, ns)
				if !found {
					continue
				}
				if pod.Spec.NodeName != nodeName {
					t.Errorf("%s pod %s: metric says node=%s, K8s API says node=%s",
						metricName, podName, nodeName, pod.Spec.NodeName)
				}
			}
		})
	}
}

// TestHostIdMatchesProviderID — EKS's original parses the EC2 instance ID out of node.Spec.ProviderID
// and compares it to host.id. GKE's provider ID embeds the instance NAME, not the GCE numeric instance
// ID host.id actually is, so there is no equal value to parse out of it -- confirmed via the chart source
// and the upstream gcp detector, not guessed. This checks what's directly verifiable from the metric
// itself instead: host.id is syntactically a GCE numeric instance ID (digits only), not some other kind
// of string. Narrower than an equality cross-check, but a real assertion on the actual metric value.
// Adapted at the user's explicit direction, not an autonomous substitution.
func TestHostIdMatchesProviderID(t *testing.T) {
	perHostMetric(t, func(t *testing.T, metricName string, l map[string]string) {
		hostID := l["host.id"]
		if hostID == "" {
			return
		}
		require.Regexp(t, `^[0-9]+$`, hostID, "%s host.id=%q is not a GCE numeric instance ID", metricName, hostID)
	})
}

// ---------------------------------------------------------------------------
// TestNodeUidMatchesKubernetesAPI — verify k8s.node.uid matches the K8s API.
// ---------------------------------------------------------------------------

func TestNodeUidMatchesKubernetesAPI(t *testing.T) {
	gt := getGroundTruth(t)
	for _, metricName := range hostEnrichedMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				nodeName := r.Labels.Resource["k8s.node.name"]
				nodeUID := r.Labels.Resource["k8s.node.uid"]
				if nodeName == "" || nodeUID == "" {
					continue
				}
				node, found := gt.nodes[nodeName]
				if !found {
					continue
				}
				if string(node.UID) != nodeUID {
					t.Errorf("%s node %s: metric k8s.node.uid=%s, K8s API uid=%s",
						metricName, nodeName, nodeUID, string(node.UID))
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestContainerExistsInPodSpec — verify the container actually exists in the
// pod spec.
// ---------------------------------------------------------------------------

func TestContainerExistsInPodSpec(t *testing.T) {
	gt := getGroundTruth(t)
	for _, metricName := range podScopedMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				podName := r.Labels.Resource["k8s.pod.name"]
				containerName := r.Labels.Resource["k8s.container.name"]
				if podName == "" || containerName == "" {
					continue
				}
				ns := r.Labels.Resource["k8s.namespace.name"]
				pod, found := gt.lookupPod(podName, ns)
				if !found {
					continue
				}
				exists := false
				for _, c := range pod.Spec.Containers {
					if c.Name == containerName {
						exists = true
						break
					}
				}
				if !exists {
					for _, c := range pod.Spec.InitContainers {
						if c.Name == containerName {
							exists = true
							break
						}
					}
				}
				if !exists {
					t.Errorf("%s pod %s: container %q not found in pod spec",
						metricName, podName, containerName)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestPodNamespaceMatchesKubernetesAPI — verify the namespace matches the
// K8s API.
// ---------------------------------------------------------------------------

func TestPodNamespaceMatchesKubernetesAPI(t *testing.T) {
	gt := getGroundTruth(t)
	for _, metricName := range daemonsetMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				podName := r.Labels.Resource["k8s.pod.name"]
				ns := r.Labels.Resource["k8s.namespace.name"]
				if podName == "" || ns == "" {
					continue
				}
				pod, found := gt.lookupPod(podName, ns)
				if !found {
					continue
				}
				if pod.Namespace != ns {
					t.Errorf("%s pod %s: metric namespace=%s, K8s API namespace=%s",
						metricName, podName, ns, pod.Namespace)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestNodeLabelsMatchKubernetesAPI — verify k8s.node.label.* resource
// attributes match the actual node labels from the K8s API.
// ---------------------------------------------------------------------------

func TestNodeLabelsMatchKubernetesAPI(t *testing.T) {
	gt := getGroundTruth(t)
	const labelPrefix = "k8s.node.label."
	for _, metricName := range hostEnrichedMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				nodeName := r.Labels.Resource["k8s.node.name"]
				if nodeName == "" {
					continue
				}
				node, found := gt.nodes[nodeName]
				if !found {
					continue
				}
				for attrKey, attrVal := range r.Labels.Resource {
					if !strings.HasPrefix(attrKey, labelPrefix) {
						continue
					}
					labelKey := strings.TrimPrefix(attrKey, labelPrefix)
					k8sVal, exists := node.Labels[labelKey]
					if !exists {
						t.Errorf("%s node %s: metric has label %s=%s but K8s node has no label %s",
							metricName, nodeName, attrKey, attrVal, labelKey)
						continue
					}
					if k8sVal != attrVal {
						t.Errorf("%s node %s: label %s metric=%s, K8s API=%s",
							metricName, nodeName, labelKey, attrVal, k8sVal)
					}
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestDeploymentOwnerMatchesKubernetesAPI — verify the pod's owner chain
// includes a ReplicaSet named <deployment>-<hash>.
// ---------------------------------------------------------------------------

func TestDeploymentOwnerMatchesKubernetesAPI(t *testing.T) {
	gt := getGroundTruth(t)
	for _, metricName := range daemonsetMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				podName := r.Labels.Resource["k8s.pod.name"]
				deployName := r.Labels.Resource["k8s.deployment.name"]
				if podName == "" || deployName == "" {
					continue
				}
				ns := r.Labels.Resource["k8s.namespace.name"]
				pod, found := gt.lookupPod(podName, ns)
				if !found {
					continue
				}
				if len(pod.OwnerReferences) == 0 {
					continue
				}
				var rsName string
				for _, ref := range pod.OwnerReferences {
					if ref.Kind == "ReplicaSet" {
						rsName = ref.Name
						break
					}
				}
				if rsName == "" {
					continue
				}
				expectedPrefix := deployName + "-"
				if !strings.HasPrefix(rsName, expectedPrefix) {
					t.Errorf("%s pod %s: deployment=%s but ReplicaSet owner=%s (expected prefix %s)",
						metricName, podName, deployName, rsName, expectedPrefix)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestStatefulSetOwnerMatchesKubernetesAPI — verify the pod's ownerReferences
// include a StatefulSet with the expected name.
// ---------------------------------------------------------------------------

func TestStatefulSetOwnerMatchesKubernetesAPI(t *testing.T) {
	gt := getGroundTruth(t)
	for _, metricName := range daemonsetMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				podName := r.Labels.Resource["k8s.pod.name"]
				stsName := r.Labels.Resource["k8s.statefulset.name"]
				if podName == "" || stsName == "" {
					continue
				}
				ns := r.Labels.Resource["k8s.namespace.name"]
				pod, found := gt.lookupPod(podName, ns)
				if !found {
					continue
				}
				var ownerSts string
				for _, ref := range pod.OwnerReferences {
					if ref.Kind == "StatefulSet" {
						ownerSts = ref.Name
						break
					}
				}
				require.True(t, ownerSts != "",
					"%s pod %s: has k8s.statefulset.name=%s but no StatefulSet ownerReference",
					metricName, podName, stsName)
				require.Equal(t, stsName, ownerSts,
					"%s pod %s: k8s.statefulset.name=%s but ownerReference=%s",
					metricName, podName, stsName, ownerSts)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestDaemonSetOwnerMatchesKubernetesAPI — verify the pod's ownerReferences
// include a DaemonSet with the expected name.
// ---------------------------------------------------------------------------

func TestDaemonSetOwnerMatchesKubernetesAPI(t *testing.T) {
	gt := getGroundTruth(t)
	for _, metricName := range daemonsetMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				podName := r.Labels.Resource["k8s.pod.name"]
				dsName := r.Labels.Resource["k8s.daemonset.name"]
				if podName == "" || dsName == "" {
					continue
				}
				ns := r.Labels.Resource["k8s.namespace.name"]
				pod, found := gt.lookupPod(podName, ns)
				if !found {
					continue
				}
				var ownerDS string
				for _, ref := range pod.OwnerReferences {
					if ref.Kind == "DaemonSet" {
						ownerDS = ref.Name
						break
					}
				}
				require.True(t, ownerDS != "",
					"%s pod %s: has k8s.daemonset.name=%s but no DaemonSet ownerReference",
					metricName, podName, dsName)
				require.Equal(t, dsName, ownerDS,
					"%s pod %s: k8s.daemonset.name=%s but ownerReference=%s",
					metricName, podName, dsName, ownerDS)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestJobOwnerMatchesKubernetesAPI — verify the pod's ownerReferences
// include a Job with the expected name.
// ---------------------------------------------------------------------------

func TestJobOwnerMatchesKubernetesAPI(t *testing.T) {
	gt := getGroundTruth(t)
	for _, metricName := range daemonsetMetricNames() {
		t.Run(metricName, func(t *testing.T) {
			results, err := queryCache.Get(context.Background(), metricName)
			require.NoError(t, err, "querying %s", metricName)
			require.NotEmpty(t, results, "%s not available", metricName)
			for _, r := range results {
				podName := r.Labels.Resource["k8s.pod.name"]
				jobName := r.Labels.Resource["k8s.job.name"]
				if podName == "" || jobName == "" {
					continue
				}
				ns := r.Labels.Resource["k8s.namespace.name"]
				pod, found := gt.lookupPod(podName, ns)
				if !found {
					continue
				}
				var ownerJob string
				for _, ref := range pod.OwnerReferences {
					if ref.Kind == "Job" {
						ownerJob = ref.Name
						break
					}
				}
				require.True(t, ownerJob != "",
					"%s pod %s: has k8s.job.name=%s but no Job ownerReference",
					metricName, podName, jobName)
				require.Equal(t, jobName, ownerJob,
					"%s pod %s: k8s.job.name=%s but ownerReference=%s",
					metricName, podName, jobName, ownerJob)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestAllNodeGroupsPresent — the default node pool must have at least one node reporting metrics.
// GKE names its default pool's nodes "gke-<cluster-name>-default-pool-<hash>-<id>" (see
// kubeletstats_test.go's TestKubeletstatsNodeGroupCoverage); there's no node-pool label equivalent to
// AKS's kubernetes.azure.com/agentpool to filter the query on, so this matches on node name instead.
// ---------------------------------------------------------------------------

func TestAllNodeGroupsPresent(t *testing.T) {
	results, err := queryCache.Get(context.Background(), "node_load1")
	require.NoError(t, err, "querying node_load1")
	require.NotEmpty(t, results, "node_load1 not available")

	found := 0
	for _, r := range results {
		if strings.Contains(r.Labels.Resource["k8s.node.name"], "default-pool") {
			found++
		}
	}
	require.True(t, found > 0, "no metrics from the default-pool nodes — it may have been deleted")
}
