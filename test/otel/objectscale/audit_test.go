// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package objectscale

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestSummarizeAttribution(t *testing.T) {
	msgs := []string{
		`{"verb":"watch","requestURI":"/api/v1/pods?fieldSelector=spec.nodeName%3Dnode-a&watch=true",
		  "user":{"username":"system:serviceaccount:amazon-cloudwatch:cloudwatch-agent",
		   "extra":{"authentication.kubernetes.io/pod-name":["cloudwatch-agent-x"],"authentication.kubernetes.io/node-name":["node-a"],
		            "authentication.kubernetes.io/credential-id":["JTI=1"]}},
		  "objectRef":{"resource":"pods"}}`,
		`{"verb":"list","requestURI":"/apis/apps/v1/replicasets?limit=500",
		  "user":{"username":"system:serviceaccount:amazon-cloudwatch:cloudwatch-agent",
		   "extra":{"authentication.kubernetes.io/pod-name":["cloudwatch-agent-cluster-scraper-y"]}},
		  "objectRef":{"resource":"replicasets","apiGroup":"apps"}}`,
		`{"verb":"list","requestURI":"/api/v1/nodes","user":{"username":"system:serviceaccount:amazon-cloudwatch:kube-state-metrics"},
		  "objectRef":{"resource":"nodes"}}`,
	}
	var events []AuditEvent
	for _, m := range msgs {
		e, err := ParseAuditEvent(m)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	got := SummarizeAttribution(events)
	if len(got) != 2 {
		t.Fatalf("got %d usernames, want 2", len(got))
	}
	agent, ksm := got[0], got[1]
	if agent.Events != 2 || agent.WithPodName != 2 || agent.WithNodeName != 1 ||
		strings.Join(agent.PodNames, ",") != "cloudwatch-agent-cluster-scraper-y,cloudwatch-agent-x" ||
		strings.Join(agent.NodeNames, ",") != "node-a" || len(agent.ExtraKeys) != 3 {
		t.Errorf("agent attribution = %+v", agent)
	}
	if !strings.Contains(agent.Examples[1], "list apps/replicasets /apis/apps/v1/replicasets") {
		t.Errorf("example = %q", agent.Examples[1])
	}
	if ksm.Events != 1 || ksm.WithPodName != 0 || ksm.PodNames != nil {
		t.Errorf("ksm attribution = %+v", ksm)
	}
	if _, err := ParseAuditEvent("{"); err == nil {
		t.Error("bad JSON: want error")
	}
}

func TestSeedPod(t *testing.T) {
	nodes := []string{"kwok-0", "kwok-1"}
	p := SeedPod("fx-seed", 3, nodes)
	if p.Name != "seed-00003" || p.Namespace != "fx-seed" || p.Spec.NodeName != "kwok-1" {
		t.Errorf("pod = %s/%s on %s", p.Namespace, p.Name, p.Spec.NodeName)
	}
	if len(p.Labels) != 20 || len(p.Annotations) != 5 {
		t.Errorf("got %d labels and %d annotations, want 20 and 5", len(p.Labels), len(p.Annotations))
	}
	if len(p.Spec.Tolerations) != 1 || p.Spec.Tolerations[0].Key != KwokNodeTaint.Key {
		t.Errorf("tolerations = %+v", p.Spec.Tolerations)
	}
}

func TestBackoffDo(t *testing.T) {
	b := Backoff{Initial: time.Millisecond, Max: 2 * time.Millisecond, MaxAttempts: 4}
	throttled := apierrors.NewTooManyRequests("slow down", 1)

	calls := 0
	retries, err := b.Do(context.Background(), func() error {
		if calls++; calls < 3 {
			return throttled
		}
		return nil
	})
	if err != nil || retries != 2 {
		t.Errorf("retries=%d err=%v, want 2 nil", retries, err)
	}

	calls = 0
	retries, err = b.Do(context.Background(), func() error { calls++; return throttled })
	if !apierrors.IsTooManyRequests(err) || retries != 3 || calls != 4 {
		t.Errorf("always throttled: retries=%d calls=%d err=%v", retries, calls, err)
	}

	calls = 0
	other := errors.New("bad request")
	if retries, err := b.Do(context.Background(), func() error { calls++; return other }); err != other || retries != 0 || calls != 1 {
		t.Errorf("other error: retries=%d calls=%d err=%v", retries, calls, err)
	}
}

func TestSeed(t *testing.T) {
	b := Backoff{Initial: time.Millisecond, Max: time.Millisecond, MaxAttempts: 3}
	var throttledOnce int32
	res := Seed(context.Background(), 100, 8, b, func(ctx context.Context, i int) error {
		switch {
		case i == 7 && atomic.CompareAndSwapInt32(&throttledOnce, 0, 1):
			return apierrors.NewTooManyRequests("slow down", 1)
		case i == 9:
			return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "pods"}, "seed-00009")
		case i == 11:
			return errors.New("forbidden")
		}
		return nil
	})
	if res.Created != 99 || res.Failed != 1 || res.Retries != 1 || res.FirstError != "forbidden" || res.Workers != 8 {
		t.Errorf("Seed = %+v", res)
	}
}
