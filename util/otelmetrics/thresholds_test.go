// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func writeFile(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestThresholdsCheck(t *testing.T) {
	th, err := LoadThresholds(writeFile(t, "thresholds.json", `{
	  "calibrated": false,
	  "scenarios": {
	    "s": {"node-agent": {
	      "cpu":  {"ceiling": 10},
	      "mem":  {"ceiling": 100, "gating": false},
	      "peak": {"ceiling": 0.8}
	    }},
	    "unjudged": {"node-agent": {"cpu": {"ceiling": 10}}}
	  }}`))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := LoadScenarios(writeFile(t, "scenarios.json", `{"scenarios": {
	  "s": {"judged": true}, "unjudged": {"judged": false, "reason": "needs a fix"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	ms := []Measurement{
		{"s", "node-agent", "cpu", 9},
		{"s", "node-agent", "peak", 0.9},
		{"s", "node-agent", "mem", 120},
		{"s", "node-agent", "rss", 50},
		{"unjudged", "node-agent", "cpu", 11},
		{"undeclared", "node-agent", "cpu", 1},
	}
	want := map[string]string{
		"s/cpu":          CheckPass,
		"s/peak":         CheckFail,
		"s/mem":          CheckOverReported,
		"s/rss":          CheckNoCeiling,
		"unjudged/cpu":   CheckOverReported,
		"undeclared/cpu": CheckFail,
	}
	check := func(th Thresholds, want map[string]string) {
		t.Helper()
		got := th.Check(ms, sc)
		if len(got) != len(ms) {
			t.Fatalf("got %d results, want %d", len(got), len(ms))
		}
		for _, r := range got {
			key := r.Scenario + "/" + r.Metric
			if r.Status != want[key] {
				t.Errorf("calibrated=%v %s: status %s (%s), want %s", th.Calibrated, key, r.Status, r.Detail, want[key])
			}
			if r.Failed() != (r.Status == CheckFail) {
				t.Errorf("%s: Failed() disagrees with status", key)
			}
		}
	}
	check(th, want)

	// Once calibrated, a judged measurement without a ceiling fails.
	th.Calibrated = true
	want["s/rss"] = CheckFail
	check(th, want)
}

func TestLoadThresholdsErrors(t *testing.T) {
	if _, err := LoadThresholds(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("missing file: want error")
	}
	if _, err := LoadScenarios(writeFile(t, "bad.json", "{")); err == nil {
		t.Error("bad JSON: want error")
	}
}

func TestStatsMeasurements(t *testing.T) {
	ms := StatsMeasurements("s", "r", WindowStats{WorkingSetMedianMiB: 1, WorkingSetLimitMiB: 512, PeakFractionOfLimit: 0.5})
	names := map[string]bool{}
	for _, m := range ms {
		names[m.Metric] = true
	}
	for _, n := range []string{"workingSetMedianMiB", "workingSetPeakMiB", "rssMedianMiB", "cpuMeanMillicores", "slopeMiBPerHour", "peakWorkingSetFractionOfLimit"} {
		if !names[n] {
			t.Errorf("missing %s", n)
		}
	}
	if len(StatsMeasurements("s", "r", WindowStats{})) != 5 {
		t.Error("no limit: want no fraction-of-limit measurement")
	}
}

func agentPod() corev1.Pod {
	start := metav1.NewTime(t0)
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "amazon-cloudwatch", Name: "cloudwatch-agent-abc"},
		Spec: corev1.PodSpec{NodeName: "node-a", Containers: []corev1.Container{{
			Name:  "otc-container",
			Image: "public.ecr.aws/cloudwatch-agent/cloudwatch-agent:1.2.3",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("512Mi"),
			}},
		}}},
		Status: corev1.PodStatus{
			Phase:     corev1.PodRunning,
			StartTime: &start,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:    "otc-container",
				ImageID: "public.ecr.aws/cloudwatch-agent/cloudwatch-agent@sha256:abcd",
				State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
}

func TestRunSummary(t *testing.T) {
	s := NewRunSummary("otel_objectscale", "c", "us-west-2")
	node := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"node.kubernetes.io/instance-type": "m6i.large"}},
		Spec:       corev1.NodeSpec{ProviderID: "aws:///us-west-2a/i-0123456789abcdef0"},
	}
	if got := NodeInfoFrom(node, "measured"); got != (NodeInfo{Role: "measured", InstanceID: "i-0123456789abcdef0", InstanceType: "m6i.large"}) {
		t.Errorf("NodeInfoFrom = %+v", got)
	}
	info := PodInfoFrom(agentPod(), t0.Add(10*time.Minute))
	if info.ImageDigest != "sha256:abcd" || info.AgeAtMeasurement != "10m0s" || info.MemoryLimitMiB != 512 || info.Node != "node-a" {
		t.Errorf("PodInfoFrom = %+v", info)
	}
	if PodMemoryLimitBytes(agentPod()) != 512*mib {
		t.Error("PodMemoryLimitBytes wrong")
	}
	noLimit := agentPod()
	noLimit.Spec.Containers = append(noLimit.Spec.Containers, corev1.Container{Name: "sidecar"})
	if PodMemoryLimitBytes(noLimit) != 0 {
		t.Error("container without a limit: want 0")
	}

	s.SetPod("node-agent", info)
	s.SetStep("zero", StepSummary{Roles: map[string]WindowStats{"node-agent": {Samples: 20}}})
	s.SetDuration("zero", 90*time.Second)
	s.SetNote("spike", map[string]int{"n": 1})
	s.AddResults([]CheckResult{{Measurement: Measurement{"s", "r", "m", 1}, Status: CheckPass}})
	s.AddFailure("x")

	dir := t.TempDir()
	var out bytes.Buffer
	if err := s.Write(&out, dir); err != nil {
		t.Fatal(err)
	}
	log := out.String()
	if !strings.HasPrefix(log, RunSummaryBegin+"\n") || !strings.HasSuffix(log, RunSummaryEnd+"\n") {
		t.Errorf("log output not bracketed by markers:\n%s", log)
	}
	b, err := os.ReadFile(filepath.Join(dir, "otel_objectscale-summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var back RunSummary
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Pods["node-agent"].ImageDigest != "sha256:abcd" || back.Steps["zero"].Roles["node-agent"].Samples != 20 ||
		back.Durations["zero"] != "1m30s" || len(back.Failures) != 1 || len(back.Results) != 1 {
		t.Errorf("round trip lost data: %s", b)
	}
}

func TestPodHealthProblems(t *testing.T) {
	healthy := agentPod()

	oom := agentPod()
	oom.Name = "oom"
	oom.Status.ContainerStatuses[0].RestartCount = 3
	oom.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}
	oom.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}

	pending := agentPod()
	pending.Name = "pending"
	pending.Status.Phase = corev1.PodPending
	pending.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "0/3 nodes are available"}}

	killedNow := agentPod()
	killedNow.Name = "killed"
	killedNow.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}}

	terminating := agentPod()
	terminating.Name = "old"
	now := metav1.NewTime(t0)
	terminating.DeletionTimestamp = &now
	terminating.Status.ContainerStatuses[0].RestartCount = 1

	lastMem := func(p PodRef) string {
		if p.Name == "oom" {
			return "63.9 MiB"
		}
		return ""
	}
	problems := PodHealthProblems([]corev1.Pod{healthy, oom, pending, killedNow, terminating}, lastMem)
	if len(problems) != 3 {
		t.Fatalf("got %d problems, want 3: %q", len(problems), problems)
	}
	for i, want := range [][]string{
		{"amazon-cloudwatch/oom on node node-a", "restarted 3 times", "OOMKilled (exit 137)", "CrashLoopBackOff", "last sampled memory 63.9 MiB"},
		{"amazon-cloudwatch/pending", "phase Pending", "0/3 nodes are available"},
		{"amazon-cloudwatch/killed", "terminated: OOMKilled"},
	} {
		for _, w := range want {
			if !strings.Contains(problems[i], w) {
				t.Errorf("problem %d %q does not contain %q", i, problems[i], w)
			}
		}
	}
	if TotalRestarts([]corev1.Pod{healthy, oom}) != 3 {
		t.Error("TotalRestarts wrong")
	}
}

func TestExporterRejections(t *testing.T) {
	logs := strings.Join([]string{
		`2026-01-02T03:00:00Z info service started`,
		`2026-01-02T03:00:01Z error Exporting failed. Dropping data. {"dropped_items": 10}`,
		`2026-01-02T03:00:02Z warn sending queue is full`,
		`2026-01-02T03:00:03Z info Exporting failed. Will retry the request after interval.`,
		`2026-01-02T03:00:04Z error Rejecting data`,
	}, "\n")
	got := ExporterRejections(logs, 0)
	if len(got) != 3 {
		t.Fatalf("got %d lines, want 3: %q", len(got), got)
	}
	if len(ExporterRejections(logs, 2)) != 2 {
		t.Error("limit not applied")
	}
	if len(ExporterRejections("all fine\n", 0)) != 0 {
		t.Error("clean log: want none")
	}
}

func TestPodHealthIssuesPending(t *testing.T) {
	scheduling := agentPod()
	scheduling.Name = "scheduling"
	scheduling.Status.Phase = corev1.PodPending
	scheduling.Status.ContainerStatuses = nil

	pulling := agentPod()
	pulling.Name = "pulling"
	pulling.Status.Phase = corev1.PodPending
	pulling.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}

	got := PodHealthIssues([]corev1.Pod{scheduling, pulling}, nil)
	if len(got) != 2 {
		t.Fatalf("got %d issues, want 2", len(got))
	}
	if !got[0].Pending || got[1].Pending {
		t.Errorf("Pending = %v, %v; want true for a pod only waiting to schedule, false for one that cannot pull its image", got[0].Pending, got[1].Pending)
	}
	if !strings.Contains(got[1].String(), "phase Pending; container otc-container waiting: ImagePullBackOff") {
		t.Errorf("String() = %q", got[1].String())
	}
}
