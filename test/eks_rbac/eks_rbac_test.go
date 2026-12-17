// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Package eks_rbac checks that the agent pods installed by the
// amazon-cloudwatch-observability chart work with the chart's RBAC: the
// cluster-level leader lock is held and renewed, and no agent or fluent-bit
// pod logs an RBAC denial for its service account.
package eks_rbac

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
)

const (
	agentNamespace = "amazon-cloudwatch"
	// leaderLockName is the ConfigMap lock the Container Insights receiver
	// elects its cluster-metrics leader on.
	leaderLockName = "cwagent-clusterleader"
	// maxRenewAge bounds how old the lock's renewTime may be. The leader
	// renews every few seconds; a lock it cannot update goes stale.
	maxRenewAge = 5 * time.Minute

	agentPodSelector     = "app.kubernetes.io/component=amazon-cloudwatch-agent"
	fluentBitPodSelector = "k8s-app=fluent-bit"

	containerInsightsNamespace = "ContainerInsights"
)

// forbiddenMarker is the API server's denial text for any service account in
// the agent namespace.
var forbiddenMarker = `is forbidden: User "system:serviceaccount:` + agentNamespace + `:`

// clusterLevelMetrics are emitted only by the elected leader.
var clusterLevelMetrics = []string{
	"cluster_node_count",
	"cluster_failed_node_count",
	"namespace_number_of_running_pods",
}

func init() {
	environment.RegisterEnvironmentMetaDataFlags()
}

func kubeClient(t *testing.T) kubernetes.Interface {
	t.Helper()
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = filepath.Join(os.Getenv("HOME"), ".kube", "config")
	}
	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err, "building kubeconfig")
	cs, err := kubernetes.NewForConfig(restConfig)
	require.NoError(t, err, "creating K8s clientset")
	return cs
}

// TestLeaderLockSingleHolder checks the leader lock has one holder that is
// still renewing it, and that the leader-only cluster metrics reach CloudWatch.
func TestLeaderLockSingleHolder(t *testing.T) {
	env := environment.GetEnvironmentMetaData()
	require.NotEmpty(t, env.EKSClusterName, "eksClusterName flag not set")
	if env.Region != "" {
		require.NoError(t, awsservice.ConfigureAWSClients(env.Region))
	}
	cs := kubeClient(t)

	var record resourcelock.LeaderElectionRecord
	var lastErr error
	for attempt := 0; attempt < 10; attempt++ {
		record, lastErr = readLeaderRecord(cs)
		if lastErr == nil && time.Since(record.RenewTime.Time) < maxRenewAge {
			break
		}
		t.Logf("leader lock not ready (attempt %d): err=%v holder=%q renewTime=%s", attempt+1, lastErr, record.HolderIdentity, record.RenewTime)
		time.Sleep(30 * time.Second)
	}
	require.NoError(t, lastErr, "reading leader lock %s/%s", agentNamespace, leaderLockName)
	require.NotEmpty(t, record.HolderIdentity, "leader lock %s has no holder", leaderLockName)
	require.Less(t, time.Since(record.RenewTime.Time), maxRenewAge,
		"leader lock %s held by %q was last renewed at %s", leaderLockName, record.HolderIdentity, record.RenewTime)
	t.Logf("leader lock %s held by %q, renewed %s ago, %d transition(s)",
		leaderLockName, record.HolderIdentity, time.Since(record.RenewTime.Time).Round(time.Second), record.LeaderTransitions)

	filter := []types.DimensionFilter{{Name: aws.String("ClusterName"), Value: aws.String(env.EKSClusterName)}}
	for _, name := range clusterLevelMetrics {
		t.Run(name, func(t *testing.T) {
			awsservice.ValidateMetricWithTest(t, name, containerInsightsNamespace, filter, 5, 30*time.Second)
		})
	}
}

func readLeaderRecord(cs kubernetes.Interface) (resourcelock.LeaderElectionRecord, error) {
	var record resourcelock.LeaderElectionRecord
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cm, err := cs.CoreV1().ConfigMaps(agentNamespace).Get(ctx, leaderLockName, metav1.GetOptions{})
	if err != nil {
		return record, err
	}
	raw, ok := cm.Annotations[resourcelock.LeaderElectionRecordAnnotationKey]
	if !ok {
		return record, fmt.Errorf("ConfigMap %s has no %s annotation", leaderLockName, resourcelock.LeaderElectionRecordAnnotationKey)
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return record, fmt.Errorf("parsing %s annotation %q: %w", resourcelock.LeaderElectionRecordAnnotationKey, raw, err)
	}
	return record, nil
}

// TestNoRBACForbiddenInLogs checks that no agent (per-node and cluster-scraper)
// or fluent-bit container logged an API denial for a service account in the
// agent namespace.
func TestNoRBACForbiddenInLogs(t *testing.T) {
	cs := kubeClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	agentPods := listPods(ctx, t, cs, agentPodSelector)
	require.NotEmpty(t, agentPods, "no pods match %s in %s", agentPodSelector, agentNamespace)
	pods := append(agentPods, listPods(ctx, t, cs, fluentBitPodSelector)...)

	var hits []string
	for _, pod := range pods {
		for _, c := range pod.Spec.Containers {
			for _, previous := range []bool{false, true} {
				if previous && !restarted(pod, c.Name) {
					continue
				}
				raw, err := cs.CoreV1().Pods(agentNamespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: c.Name, Previous: previous}).DoRaw(ctx)
				if previous && err != nil {
					t.Logf("no previous logs for %s/%s: %v", pod.Name, c.Name, err)
					continue
				}
				require.NoError(t, err, "reading logs of %s/%s", pod.Name, c.Name)
				for _, line := range forbiddenLines(raw) {
					hits = append(hits, fmt.Sprintf("%s/%s: %s", pod.Name, c.Name, line))
				}
			}
		}
	}
	t.Logf("scanned %d pod(s) for %q", len(pods), forbiddenMarker)
	if len(hits) > 20 {
		hits = append(hits[:20], fmt.Sprintf("... and %d more", len(hits)-20))
	}
	require.Empty(t, hits, "RBAC denials in agent namespace pod logs")
}

func listPods(ctx context.Context, t *testing.T, cs kubernetes.Interface, selector string) []corev1.Pod {
	t.Helper()
	list, err := cs.CoreV1().Pods(agentNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	require.NoError(t, err, "listing pods %s", selector)
	t.Logf("%d pod(s) match %s", len(list.Items), selector)
	return list.Items
}

func restarted(pod corev1.Pod, container string) bool {
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == container {
			return s.RestartCount > 0
		}
	}
	return false
}

// forbiddenLines returns the log lines holding forbiddenMarker. JSON-encoded
// log fields escape the quotes, so those are unescaped before matching.
func forbiddenLines(raw []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(strings.ReplaceAll(line, `\"`, `"`), forbiddenMarker) {
			out = append(out, line)
		}
	}
	return out
}
