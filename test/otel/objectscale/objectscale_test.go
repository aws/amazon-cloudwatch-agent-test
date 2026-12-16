//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package objectscale

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/aws/amazon-cloudwatch-agent-test/util/otelmetrics"
)

const (
	jobName          = "otel_objectscale"
	scenarioZero     = "objectscale-zero"
	readyTimeout     = 5 * time.Minute
	kwokReadyTimeout = 3 * time.Minute
	// kwokSettle is how long kwok nodes must have been Ready before the
	// placement check, so the DaemonSet controller has had time to act on them.
	kwokSettle = time.Minute
	// plateauDeadline is the node agent pod age by which the zero step must
	// have found its plateau: the earliest window ends at
	// DefaultPlateau.MinPodAge, and the spread rule gets 5 minutes more.
	plateauDeadline = 20 * time.Minute
	thresholdsFile  = "resources/thresholds.json"
	scenariosFile   = "resources/scenarios.json"
	pollInterval    = 10 * time.Second
)

// run holds what one step hands to the next.
type run struct {
	cs      kubernetes.Interface
	summary *otelmetrics.RunSummary
	nodes   ClusterNodes
	// pods are the measured pods, by role.
	pods    map[string]corev1.Pod
	sampler *otelmetrics.ResourceSampler
	// installedAt is when the chart's namespace was created.
	installedAt time.Time
}

// TestObjectScale runs the object-scale job's steps in order and stops at the
// first failing one: a later step's numbers mean nothing once an earlier
// check has failed.
func TestObjectScale(t *testing.T) {
	r := &run{cs: clientset(t, 50, 100), summary: otelmetrics.NewRunSummary(jobName, clusterName, region)}
	r.summary.ChartRef, r.summary.ChartCommit = *chartRef, *chartCommit
	defer func() {
		if err := r.summary.Write(os.Stdout, *summaryDir); err != nil {
			t.Errorf("writing run summary: %v", err)
		}
	}()

	steps := []struct {
		name string
		fn   func(*testing.T, *run)
	}{
		{"health-before", testHealthBefore},
		{"placement", testPlacement},
		{"zero-step", testZeroStep},
		{"health-after", testHealthAfter},
		{"spike-audit-attribution", testSpikeAuditAttribution},
		{"spike-seeding-rate", testSpikeSeedingRate},
	}
	for _, s := range steps {
		start := time.Now()
		ok := t.Run(s.name, func(t *testing.T) { s.fn(t, r) })
		r.summary.SetDuration(s.name, time.Since(start))
		if !ok {
			r.summary.AddFailure(s.name)
			t.Fatalf("step %s failed; later steps skipped", s.name)
		}
	}
}

// testHealthBefore waits for every chart workload to be ready and fails as
// soon as a chart pod restarts or cannot run.
func testHealthBefore(t *testing.T, r *run) {
	ctx := context.Background()
	ns, err := r.cs.CoreV1().Namespaces().Get(ctx, ChartNamespace, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting namespace %s: %v", ChartNamespace, err)
	}
	r.installedAt = ns.CreationTimestamp.Time

	deadline := time.Now().Add(readyTimeout)
	for {
		pods, err := r.cs.CoreV1().Pods(ChartNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("listing chart pods: %v", err)
		}
		var fatal []string
		for _, h := range otelmetrics.PodHealthIssues(pods.Items, nil) {
			if !h.Pending {
				fatal = append(fatal, h.String())
			}
		}
		if len(fatal) > 0 {
			t.Fatalf("health check: chart pods are not healthy:\n%s", strings.Join(fatal, "\n"))
		}
		notReady, err := notReadyWorkloads(ctx, r.cs)
		if err != nil {
			t.Fatal(err)
		}
		if len(notReady) == 0 {
			return
		}
		if time.Now().After(deadline) {
			problems := otelmetrics.PodHealthProblems(pods.Items, nil)
			t.Fatalf("health check: chart workloads not ready after %s:\n%s\npod problems:\n%s",
				readyTimeout, strings.Join(notReady, "\n"), strings.Join(problems, "\n"))
		}
		time.Sleep(pollInterval)
	}
}

func notReadyWorkloads(ctx context.Context, cs kubernetes.Interface) ([]string, error) {
	var out []string
	dss, err := cs.AppsV1().DaemonSets(ChartNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing DaemonSets: %w", err)
	}
	for _, ds := range dss.Items {
		st := ds.Status
		if st.NumberReady != st.DesiredNumberScheduled || st.UpdatedNumberScheduled != st.DesiredNumberScheduled {
			out = append(out, fmt.Sprintf("DaemonSet %s: %d of %d ready, %d updated", ds.Name, st.NumberReady, st.DesiredNumberScheduled, st.UpdatedNumberScheduled))
		}
	}
	deps, err := cs.AppsV1().Deployments(ChartNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing Deployments: %w", err)
	}
	for _, d := range deps.Items {
		want := int32(1)
		if d.Spec.Replicas != nil {
			want = *d.Spec.Replicas
		}
		st := d.Status
		if st.ReadyReplicas != want || st.UpdatedReplicas != want || st.Replicas != want {
			out = append(out, fmt.Sprintf("Deployment %s: %d of %d ready, %d updated, %d total", d.Name, st.ReadyReplicas, want, st.UpdatedReplicas, st.Replicas))
		}
	}
	sort.Strings(out)
	return out, nil
}

// testPlacement checks that no chart pod runs on a kwok node and that only
// allowed pods run on the measured and agents nodes.
func testPlacement(t *testing.T, r *run) {
	ctx := context.Background()
	deadline := time.Now().Add(kwokReadyTimeout + kwokSettle)
	var nodes *corev1.NodeList
	for {
		var err error
		nodes, err = r.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("listing nodes: %v", err)
		}
		ready := ReadyKwokNodes(nodes.Items, time.Now(), kwokSettle)
		if len(ready) >= *kwokNodes {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("infrastructure failure: %d of %d kwok nodes Ready for %s after %s: %v",
				len(ready), *kwokNodes, kwokSettle, kwokReadyTimeout+kwokSettle, ready)
		}
		time.Sleep(pollInterval)
	}
	c, err := ClassifyNodes(nodes.Items)
	if err != nil {
		t.Fatalf("infrastructure failure: %v", err)
	}
	r.nodes = c
	r.summary.Nodes = map[string]otelmetrics.NodeInfo{}
	for _, n := range nodes.Items {
		if role := n.Labels[perfRoleLabel]; role != "" {
			r.summary.Nodes[n.Name] = otelmetrics.NodeInfoFrom(n, role)
		}
	}
	r.summary.SetNote("kwokNodes", c.Kwok)

	pods, err := r.cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing pods: %v", err)
	}
	dss, err := r.cs.AppsV1().DaemonSets(ChartNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing DaemonSets: %v", err)
	}
	onKwok := append(ChartPodsOnKwokNodes(pods.Items, c.Kwok), DaemonSetsTargetingKwokNodes(dss.Items, c.Real)...)
	if len(onKwok) > 0 {
		t.Errorf("kwok-node check: chart workloads are on kwok nodes:\n%s", strings.Join(onKwok, "\n"))
	} else {
		t.Logf("kwok-node check: no chart pod on the %d kwok nodes %v", len(c.Kwok), c.Kwok)
	}
	if bad := DisallowedPods(pods.Items, c); len(bad) > 0 {
		t.Errorf("allowed-pods check: pods that may not run on the measured node %s or the agents node %s:\n%s",
			c.Measured, c.Agents, strings.Join(bad, "\n"))
	} else {
		t.Logf("allowed-pods check: only allowed pods on nodes %s and %s", c.Measured, c.Agents)
	}

	r.pods, err = measuredPods(ctx, r.cs, c)
	if err != nil {
		t.Errorf("allowed-pods check: %v", err)
	}
}

// measuredPods finds the pod of each measured role and checks it is on the
// node it is measured on.
func measuredPods(ctx context.Context, cs kubernetes.Interface, c ClusterNodes) (map[string]corev1.Pod, error) {
	out := map[string]corev1.Pod{}
	var problems []string
	ds, err := cs.AppsV1().DaemonSets(ChartNamespace).Get(ctx, nodeAgentDaemonSet, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting DaemonSet %s: %w", nodeAgentDaemonSet, err)
	}
	agents, err := podsFor(ctx, cs, ds.Spec.Selector)
	if err != nil {
		return nil, err
	}
	for _, p := range agents {
		if p.Spec.NodeName == c.Measured {
			out[RoleNodeAgent] = p
		}
	}
	if _, ok := out[RoleNodeAgent]; !ok {
		problems = append(problems, fmt.Sprintf("no %s pod on the measured node %s", nodeAgentDaemonSet, c.Measured))
	}
	roles := make([]string, 0, len(MeasuredDeployments))
	for role := range MeasuredDeployments {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		name := MeasuredDeployments[role]
		d, err := cs.AppsV1().Deployments(ChartNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			problems = append(problems, fmt.Sprintf("getting Deployment %s: %v", name, err))
			continue
		}
		pods, err := podsFor(ctx, cs, d.Spec.Selector)
		if err != nil {
			return nil, err
		}
		if len(pods) != 1 {
			problems = append(problems, fmt.Sprintf("Deployment %s has %d running pods, want 1", name, len(pods)))
			continue
		}
		if pods[0].Spec.NodeName != c.Agents {
			problems = append(problems, fmt.Sprintf("%s pod %s is on node %s, want the agents node %s", role, pods[0].Name, pods[0].Spec.NodeName, c.Agents))
		}
		out[role] = pods[0]
	}
	if len(problems) > 0 {
		return out, fmt.Errorf("%s", strings.Join(problems, "\n"))
	}
	return out, nil
}

// workingSetTrace is a series as "seconds since the first sample: MiB" pairs,
// for the run summary.
func workingSetTrace(s otelmetrics.ResourceSeries) []string {
	out := make([]string, 0, len(s.Samples))
	for _, x := range s.Samples {
		out = append(out, fmt.Sprintf("%.0f:%.2f", x.Time.Sub(s.Samples[0].Time).Seconds(), float64(x.WorkingSetBytes)/(1<<20)))
	}
	return out
}

func podsFor(ctx context.Context, cs kubernetes.Interface, sel *metav1.LabelSelector) ([]corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil {
		return nil, err
	}
	list, err := cs.CoreV1().Pods(ChartNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, err
	}
	var out []corev1.Pod
	for _, p := range list.Items {
		if p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning {
			out = append(out, p)
		}
	}
	return out, nil
}

// testZeroStep samples every measured pod until the node agent's working set
// plateaus, then records the last window as the zero measurement.
func testZeroStep(t *testing.T, r *run) {
	r.sampler = &otelmetrics.ResourceSampler{
		Fetch:    otelmetrics.KubeletSummaryFetcher(r.cs),
		Interval: otelmetrics.DefaultPollInterval,
		Pods:     map[otelmetrics.PodRef]string{},
	}
	refs := map[string]otelmetrics.PodRef{}
	for role, p := range r.pods {
		ref := otelmetrics.PodRef{Namespace: p.Namespace, Name: p.Name}
		refs[role] = ref
		r.sampler.Pods[ref] = p.Spec.NodeName
	}

	plateau := otelmetrics.DefaultPlateau
	start := time.Now()
	var nodeAgentStart time.Time
	if st := r.pods[RoleNodeAgent].Status.StartTime; st != nil {
		nodeAgentStart = st.Time
	} else {
		t.Fatalf("node agent pod %s has no start time", refs[RoleNodeAgent])
	}
	timeout := time.Until(nodeAgentStart.Add(plateauDeadline))
	if timeout < plateau.Window {
		timeout = plateau.Window
	}
	last, err := plateau.WaitForPlateau(context.Background(), r.sampler, refs[RoleNodeAgent], nodeAgentStart, timeout)
	waited := time.Since(start)
	if errs := r.sampler.Errors(); len(errs) > 0 {
		t.Logf("sampler: %d fetch errors, first: %v", len(errs), errs[0])
	}
	r.summary.SetNote("nodeAgentWorkingSetTrace", workingSetTrace(r.sampler.Series(refs[RoleNodeAgent])))
	if err != nil {
		t.Fatal(err)
	}

	from, to := last.Samples[0].Time, last.Samples[len(last.Samples)-1].Time
	step := otelmetrics.StepSummary{Roles: map[string]otelmetrics.WindowStats{}, Waited: waited.Round(time.Second).String()}
	var measurements []otelmetrics.Measurement
	roles := make([]string, 0, len(refs))
	for role := range refs {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		series := r.sampler.Series(refs[role])
		window := series.Window(from, to)
		if err := otelmetrics.CheckSampleCount(len(window), plateau.Window, otelmetrics.KubeletStatsInterval); err != nil {
			t.Errorf("infrastructure failure: %s: %v (%d repeated stats timestamps dropped)", role, err, series.Repeats)
			continue
		}
		if err := otelmetrics.CheckSampleGaps(window, otelmetrics.KubeletStatsInterval+otelmetrics.DefaultPollInterval); err != nil {
			t.Errorf("infrastructure failure: %s: %v", role, err)
			continue
		}
		stats, err := otelmetrics.Summarize(window, otelmetrics.PodMemoryLimitBytes(r.pods[role]))
		if err != nil {
			t.Errorf("%s: %v", role, err)
			continue
		}
		stats.RepeatedStatsDropped = series.Repeats
		step.Roles[role] = stats
		r.summary.SetPod(role, otelmetrics.PodInfoFrom(r.pods[role], to))
		measurements = append(measurements, otelmetrics.StatsMeasurements(scenarioZero, role, stats)...)
		t.Logf("zero step %-33s working set median %6.1f MiB, peak %6.1f MiB, RSS median %6.1f MiB, CPU %6.1f millicores, slope %+6.1f MiB/hour (%d samples, median gap %s)",
			role, stats.WorkingSetMedianMiB, stats.WorkingSetPeakMiB, stats.RSSMedianMiB, stats.CPUMeanMillicores, stats.SlopeMiBPerHour, stats.Samples, stats.MedianSampleGap)
	}
	r.summary.SetStep(scenarioZero, step)

	thresholds, err := otelmetrics.LoadThresholds(thresholdsFile)
	if err != nil {
		t.Fatalf("loading thresholds: %v", err)
	}
	scenarios, err := otelmetrics.LoadScenarios(scenariosFile)
	if err != nil {
		t.Fatalf("loading scenarios: %v", err)
	}
	results := thresholds.Check(measurements, scenarios)
	r.summary.AddResults(results)
	for _, res := range results {
		if res.Failed() {
			t.Errorf("threshold check: %s %s %s = %.2f: %s", res.Scenario, res.Role, res.Metric, res.Value, res.Detail)
		}
	}
}

// testHealthAfter repeats the pod checks and scans the measured agents' logs
// for exporter rejections.
func testHealthAfter(t *testing.T, r *run) {
	h := otelmetrics.ChartHealth{
		Clientset: r.cs,
		Namespace: ChartNamespace,
		LastMemory: func(p otelmetrics.PodRef) string {
			if r.sampler == nil {
				return ""
			}
			s := r.sampler.Series(p)
			if len(s.Samples) == 0 {
				return ""
			}
			return fmt.Sprintf("%.1f MiB working set", float64(s.Samples[len(s.Samples)-1].WorkingSetBytes)/(1<<20))
		},
	}
	for _, role := range []string{RoleNodeAgent, RoleClusterScraper} {
		if p, ok := r.pods[role]; ok && len(p.Spec.Containers) > 0 {
			h.AgentLogs = append(h.AgentLogs, otelmetrics.PodContainer{
				Pod:       otelmetrics.PodRef{Namespace: p.Namespace, Name: p.Name},
				Container: p.Spec.Containers[0].Name,
			})
		}
	}
	problems, err := h.Problems(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) > 0 {
		t.Errorf("health check:\n%s", strings.Join(problems, "\n"))
	}
}
