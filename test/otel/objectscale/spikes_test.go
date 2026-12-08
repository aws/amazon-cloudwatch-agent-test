//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package objectscale

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
)

// The spikes below measure facts later steps build on. They report what they
// find; they fail only when they cannot measure.

const (
	// auditQueryLimit is the Logs Insights maximum rows per query.
	auditQueryLimit  = 10000
	auditPollTimeout = 10 * time.Minute
	seedNamespace    = "fx-spike-seed"
	seedWorkers      = 20
	seedQPS          = 100
	seedBurst        = 200
)

// testSpikeAuditAttribution reads the agents' list and watch requests from the
// EKS audit log and reports whether each event names the pod (and node) that
// made it. The node agent and cluster scraper share a service account, so the
// audit check can only tell them apart by pod name.
func testSpikeAuditAttribution(t *testing.T, r *run) {
	logGroup := fmt.Sprintf("/aws/eks/%s/cluster", clusterName)
	query := fmt.Sprintf(`fields @message
| filter user.username like %q
| filter verb = "list" or verb = "watch"
| sort @timestamp asc
| limit %d`, ChartServiceAccountPrefix, auditQueryLimit)
	from := r.installedAt.Add(-time.Minute)
	deadline := time.Now().Add(auditPollTimeout)
	var events []AuditEvent
	for {
		rows, err := awsservice.GetLogQueryResults(logGroup, from.Unix(), time.Now().Unix(), query)
		if err != nil {
			t.Logf("audit query: %v", err)
		}
		events = events[:0]
		for _, row := range rows {
			for _, f := range row {
				if f.Field == nil || *f.Field != "@message" || f.Value == nil {
					continue
				}
				e, err := ParseAuditEvent(*f.Value)
				if err != nil {
					t.Logf("skipping audit event: %v", err)
					continue
				}
				events = append(events, e)
			}
		}
		if len(events) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(30 * time.Second)
	}
	if len(events) == 0 {
		t.Fatalf("infrastructure failure: no list or watch audit events from %s* in %s after %s",
			ChartServiceAccountPrefix, logGroup, auditPollTimeout)
	}
	if len(events) >= auditQueryLimit {
		t.Fatalf("infrastructure failure: the audit query returned %d events, its limit; later events were cut off", len(events))
	}
	attribution := SummarizeAttribution(events)
	r.summary.SetNote("auditAttribution", attribution)
	b, _ := json.MarshalIndent(attribution, "", "  ")
	t.Logf("audit attribution from %d list and watch events:\n%s", len(events), b)
	for _, a := range attribution {
		t.Logf("%s: %d of %d events carry %s, %d carry %s", a.Username, a.WithPodName, a.Events, extraPodName, a.WithNodeName, extraNodeName)
	}
}

// testSpikeSeedingRate creates pods on the kwok nodes in parallel with a raised
// client rate limit and reports how fast the API server accepted them.
func testSpikeSeedingRate(t *testing.T, r *run) {
	if *seedObjects == 0 {
		t.Skip("seedObjects is 0")
	}
	ctx := context.Background()
	cs := clientset(t, seedQPS, seedBurst)
	_, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: seedNamespace, Labels: map[string]string{"fixture.example.com/spike": "seeding-rate"},
	}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("creating namespace %s: %v", seedNamespace, err)
	}
	backoff := Backoff{Initial: 200 * time.Millisecond, Max: 5 * time.Second, MaxAttempts: 8}
	res := Seed(ctx, *seedObjects, seedWorkers, backoff, func(ctx context.Context, i int) error {
		_, err := cs.CoreV1().Pods(seedNamespace).Create(ctx, SeedPod(seedNamespace, i, r.nodes.Kwok), metav1.CreateOptions{})
		return err
	})
	res.ClientQPS, res.ClientBurst = seedQPS, seedBurst

	// How long kwok takes to report them Running.
	start := time.Now()
	running := 0
	for time.Since(start) < 3*time.Minute {
		list, err := cs.CoreV1().Pods(seedNamespace).List(ctx, metav1.ListOptions{})
		if err == nil {
			running = 0
			for _, p := range list.Items {
				if p.Status.Phase == corev1.PodRunning {
					running++
				}
			}
			if running >= res.Created {
				break
			}
		}
		time.Sleep(5 * time.Second)
	}
	note := map[string]any{"seed": res, "running": running, "allRunningAfter": time.Since(start).Round(time.Second).String()}
	r.summary.SetNote("seedingRate", note)
	t.Logf("seeding rate: %d of %d pods created in %s (%.1f per second, %d throttling retries, %d workers, client QPS %v burst %d); %d Running %s later",
		res.Created, res.Objects, res.Duration, res.PerSecond, res.Retries, res.Workers, res.ClientQPS, res.ClientBurst, running, note["allRunningAfter"])
	if res.Created < res.Objects*95/100 {
		t.Errorf("infrastructure failure: created %d of %d pods, below 95%%; first error: %s", res.Created, res.Objects, res.FirstError)
	}
}
