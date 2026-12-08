// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)

const mib = 1 << 20

func sample(sec int, wsMiB float64, cpuNanos uint64) ResourceSample {
	return ResourceSample{
		Time:                    t0.Add(time.Duration(sec) * time.Second),
		WorkingSetBytes:         uint64(wsMiB * mib),
		RSSBytes:                uint64(wsMiB * mib / 2),
		CPUUsageCoreNanoSeconds: cpuNanos,
	}
}

func TestResourceSeriesDropsRepeatedTimestamps(t *testing.T) {
	var s ResourceSeries
	if !s.Add(sample(0, 10, 0)) {
		t.Fatal("first sample dropped")
	}
	if s.Add(sample(0, 11, 5)) {
		t.Error("repeated timestamp kept")
	}
	if s.Add(sample(-5, 11, 5)) {
		t.Error("older timestamp kept")
	}
	if !s.Add(sample(15, 12, 10)) {
		t.Error("newer sample dropped")
	}
	if len(s.Samples) != 2 || s.Repeats != 2 {
		t.Errorf("got %d samples, %d repeats; want 2, 2", len(s.Samples), s.Repeats)
	}
}

func TestCPUMillicoresUsesCounters(t *testing.T) {
	// 0.25 cores for 60 s = 15e9 ns, whatever the samples in between.
	samples := []ResourceSample{sample(0, 1, 1e9), sample(7, 1, 2e9), sample(41, 1, 3e9), sample(60, 1, 16e9)}
	got, err := CPUMillicores(samples)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(got-250) > 1e-9 {
		t.Errorf("CPUMillicores = %v, want 250", got)
	}
	if _, err := CPUMillicores(samples[:1]); err == nil {
		t.Error("one sample: want error")
	}
	if _, err := CPUMillicores([]ResourceSample{sample(0, 1, 5e9), sample(15, 1, 1e9)}); err == nil {
		t.Error("counter reset: want error")
	}
}

func TestCheckSampleCount(t *testing.T) {
	window, interval := 5*time.Minute, 15*time.Second // 20 expected
	if ExpectedSamples(window, interval) != 20 {
		t.Fatalf("ExpectedSamples = %d, want 20", ExpectedSamples(window, interval))
	}
	for have, wantErr := range map[int]bool{20: false, 18: false, 17: true, 0: true} {
		if err := CheckSampleCount(have, window, interval); (err != nil) != wantErr {
			t.Errorf("CheckSampleCount(%d) error = %v, want error %v", have, err, wantErr)
		}
	}
}

func TestCheckSampleGaps(t *testing.T) {
	// The kubelet's stats refresh every 10-30 s.
	samples := []ResourceSample{sample(0, 1, 0), sample(12, 1, 0), sample(40, 1, 0), sample(55, 1, 0)}
	if err := CheckSampleGaps(samples, 30*time.Second); err != nil {
		t.Errorf("28 s gap: %v", err)
	}
	if got := MedianGap(samples); got != 15*time.Second {
		t.Errorf("MedianGap = %s, want 15s", got)
	}
	stalled := append(samples, sample(120, 1, 0))
	err := CheckSampleGaps(stalled, 30*time.Second)
	if err == nil || !strings.Contains(err.Error(), "1m5s between samples") {
		t.Errorf("65 s gap: error %v", err)
	}
	if MedianGap(samples[:1]) != 0 {
		t.Error("one sample: want 0")
	}
}

func TestParseKubeletSummary(t *testing.T) {
	body := []byte(`{"node":{"nodeName":"a"},"pods":[
	 {"podRef":{"name":"agent","namespace":"amazon-cloudwatch"},
	  "cpu":{"time":"2026-01-02T03:00:15Z","usageCoreNanoSeconds":123},
	  "memory":{"time":"2026-01-02T03:00:15Z","workingSetBytes":2097152,"rssBytes":1048576}},
	 {"podRef":{"name":"no-cpu","namespace":"kube-system"},
	  "memory":{"time":"2026-01-02T03:00:15Z","workingSetBytes":1}}]}`)
	got, err := ParseKubeletSummary(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d pods, want 1 (pods without CPU are skipped)", len(got))
	}
	s := got[PodRef{Namespace: "amazon-cloudwatch", Name: "agent"}]
	want := ResourceSample{Time: t0.Add(15 * time.Second), WorkingSetBytes: 2 * mib, RSSBytes: mib, CPUUsageCoreNanoSeconds: 123}
	if s != want {
		t.Errorf("sample = %+v, want %+v", s, want)
	}
	if _, err := ParseKubeletSummary([]byte("{")); err == nil {
		t.Error("bad JSON: want error")
	}
}

func TestResourceSamplerPoll(t *testing.T) {
	pod := PodRef{Namespace: "ns", Name: "p"}
	calls := 0
	fetch := func(ctx context.Context, node string) ([]byte, error) {
		if node == "bad" {
			return nil, errors.New("boom")
		}
		calls++
		// The second poll repeats the first stats timestamp.
		sec := []int{15, 15, 30}[calls-1]
		return []byte(fmt.Sprintf(`{"pods":[{"podRef":{"name":"p","namespace":"ns"},
		 "cpu":{"time":"2026-01-02T03:00:%02dZ","usageCoreNanoSeconds":%d},
		 "memory":{"time":"2026-01-02T03:00:%02dZ","workingSetBytes":%d}}]}`, sec, calls, sec, calls*mib)), nil
	}
	r := &ResourceSampler{Fetch: fetch, Pods: map[PodRef]string{pod: "a", {Namespace: "ns", Name: "q"}: "bad"}}
	for i := 0; i < 3; i++ {
		r.Poll(context.Background())
	}
	s := r.Series(pod)
	if len(s.Samples) != 2 || s.Repeats != 1 {
		t.Errorf("got %d samples and %d repeats, want 2 and 1", len(s.Samples), s.Repeats)
	}
	if len(r.Errors()) != 3 {
		t.Errorf("got %d errors, want 3", len(r.Errors()))
	}
}

func TestSummarize(t *testing.T) {
	samples := []ResourceSample{sample(0, 100, 0), sample(15, 104, 1.5e9), sample(30, 102, 3e9)}
	s, err := Summarize(samples, 512*mib)
	if err != nil {
		t.Fatal(err)
	}
	if s.WorkingSetMedianMiB != 102 || s.WorkingSetPeakMiB != 104 || s.RSSMedianMiB != 51 {
		t.Errorf("median/peak/rss = %v/%v/%v, want 102/104/51", s.WorkingSetMedianMiB, s.WorkingSetPeakMiB, s.RSSMedianMiB)
	}
	if math.Abs(s.CPUMeanMillicores-100) > 1e-9 {
		t.Errorf("CPU = %v, want 100", s.CPUMeanMillicores)
	}
	if math.Abs(s.PeakFractionOfLimit-104.0/512) > 1e-9 {
		t.Errorf("peak fraction = %v", s.PeakFractionOfLimit)
	}
	if _, err := Summarize(samples[:1], 0); err == nil {
		t.Error("one sample: want error")
	}
}

func TestMedianAndSlope(t *testing.T) {
	if Median([]float64{3, 1, 2}) != 2 || Median([]float64{4, 1, 3, 2}) != 2.5 || Median(nil) != 0 {
		t.Error("Median wrong")
	}
	// 1 MiB per minute = 60 MiB per hour.
	var pts []Point
	for i := 0; i < 10; i++ {
		pts = append(pts, Point{Time: t0.Add(time.Duration(i) * time.Minute), Value: 100 + float64(i)})
	}
	if got := SlopePerHour(pts); math.Abs(got-60) > 1e-9 {
		t.Errorf("SlopePerHour = %v, want 60", got)
	}
	if SlopePerHour(pts[:1]) != 0 {
		t.Error("one point: want 0")
	}
	flat := []Point{{Time: t0, Value: 1}, {Time: t0, Value: 2}}
	if SlopePerHour(flat) != 0 {
		t.Error("no time span: want 0")
	}
}

func series(from, to, step int, ws func(sec int) float64) []ResourceSample {
	var out []ResourceSample
	for sec := from; sec <= to; sec += step {
		out = append(out, sample(sec, ws(sec), uint64(sec)*1e7))
	}
	return out
}

func TestPlateauEvaluate(t *testing.T) {
	p := DefaultPlateau
	flat := func(int) float64 { return 100.4 }
	growing := func(sec int) float64 { return 100 + float64(sec)/60 } // 1 MiB per minute

	// Not yet covered: 4 minutes of flat samples.
	if r := p.Evaluate(series(0, 240, 15, flat), time.Time{}); r.Reached || r.Covered {
		t.Errorf("4 minutes: reached=%v covered=%v, want neither", r.Reached, r.Covered)
	}
	// Covered and flat.
	r := p.Evaluate(series(0, 300, 15, flat), time.Time{})
	if !r.Reached || r.SpreadMiB != 0 || len(r.Samples) != 21 {
		t.Errorf("5 flat minutes: reached=%v spread=%v samples=%d, want true 0 21", r.Reached, r.SpreadMiB, len(r.Samples))
	}
	// Growing: 5 MiB across the window, slope 60 MiB/hour.
	r = p.Evaluate(series(0, 600, 15, growing), time.Time{})
	if r.Reached || math.Abs(r.SpreadMiB-5) > 0.01 || math.Abs(r.SlopeMiBPerHour-60) > 0.5 {
		t.Errorf("growing: reached=%v spread=%v slope=%v, want false ~5 ~60", r.Reached, r.SpreadMiB, r.SlopeMiBPerHour)
	}
	// Growth that stops: only the newest window counts.
	settles := func(sec int) float64 { return math.Min(100+float64(sec)/60, 110) }
	if r := p.Evaluate(series(0, 1000, 15, settles), time.Time{}); !r.Reached {
		t.Errorf("settled after 10 minutes: not reached (spread %v)", r.SpreadMiB)
	}
	// Just under and at the 2.5 MiB spread.
	alternate := func(delta float64) func(int) float64 {
		return func(sec int) float64 {
			if sec%30 == 0 {
				return 100
			}
			return 100 + delta
		}
	}
	under := alternate(2.49)
	if r := p.Evaluate(series(0, 300, 15, under), time.Time{}); !r.Reached {
		t.Errorf("spread %v: want reached", r.SpreadMiB)
	}
	at := alternate(2.5)
	if r := p.Evaluate(series(0, 300, 15, at), time.Time{}); r.Reached {
		t.Errorf("spread %v: want not reached", r.SpreadMiB)
	}
	if r := p.Evaluate(nil, time.Time{}); r.Reached {
		t.Error("no samples: want not reached")
	}
}

func TestPlateauMinPodAge(t *testing.T) {
	p := DefaultPlateau
	flat := func(int) float64 { return 100 }
	// A pod that started 10 minutes before the first sample: the window ends
	// at pod age 15 minutes after 5 more minutes of samples.
	podStart := t0.Add(-10 * time.Minute)
	if r := p.Evaluate(series(0, 285, 15, flat), podStart); r.Reached || r.OldEnough {
		t.Errorf("window ending at pod age 14m45s: reached=%v oldEnough=%v, want neither", r.Reached, r.OldEnough)
	}
	r := p.Evaluate(series(0, 300, 15, flat), podStart)
	if !r.Reached || !r.OldEnough {
		t.Errorf("window ending at pod age 15m: reached=%v oldEnough=%v, want both", r.Reached, r.OldEnough)
	}
	// A young pod with a flat series waits for the age.
	if r := p.Evaluate(series(0, 600, 15, flat), t0); r.Reached {
		t.Error("window ending at pod age 10m: want not reached")
	}
	if r := p.Evaluate(series(0, 900, 15, flat), t0); !r.Reached {
		t.Error("window ending at pod age 15m: want reached")
	}
}

func TestPlateauTimeoutError(t *testing.T) {
	p := DefaultPlateau
	last := p.Evaluate(series(0, 900, 15, func(sec int) float64 { return 100 + float64(sec)/60 }), time.Time{})
	err := p.TimeoutError(PodRef{Namespace: "ns", Name: "agent"}, 15*time.Minute, last)
	for _, want := range []string{"infrastructure failure", "ns/agent", "15m0s", "slope 60.0 MiB/hour", "pod old enough: true"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

// summaryFor returns a kubelet summary of one pod whose stats timestamp is
// sec seconds after t0.
func summaryFor(pod PodRef, sec int, wsMiB float64) []byte {
	ts := t0.Add(time.Duration(sec) * time.Second).Format(time.RFC3339)
	return []byte(fmt.Sprintf(`{"pods":[{"podRef":{"name":%q,"namespace":%q},
	 "cpu":{"time":%q,"usageCoreNanoSeconds":%d},
	 "memory":{"time":%q,"workingSetBytes":%d}}]}`, pod.Name, pod.Namespace, ts, sec*1e7, ts, uint64(wsMiB*mib)))
}

func TestWaitForPlateau(t *testing.T) {
	pod := PodRef{Namespace: "ns", Name: "agent"}
	// Each poll reads stats 15 s newer than the last; the poll itself runs
	// every millisecond, so the test takes no real time.
	p := Plateau{Window: time.Minute, MaxSpreadMiB: 1, Slack: 15 * time.Second}
	newSampler := func(ws func(sec int) float64) *ResourceSampler {
		polls := 0
		return &ResourceSampler{
			Interval: time.Millisecond,
			Pods:     map[PodRef]string{pod: "a"},
			Fetch: func(ctx context.Context, node string) ([]byte, error) {
				sec := 15 * polls
				polls++
				return summaryFor(pod, sec, ws(sec)), nil
			},
		}
	}

	settles := func(sec int) float64 { return math.Min(100+float64(sec)/15, 110) }
	res, err := p.WaitForPlateau(context.Background(), newSampler(settles), pod, time.Time{}, 5*time.Second)
	if err != nil || !res.Reached || res.SpreadMiB != 0 {
		t.Errorf("settling series: reached=%v spread=%v err=%v", res.Reached, res.SpreadMiB, err)
	}

	growing := func(sec int) float64 { return 100 + float64(sec)/15 } // 1 MiB per sample
	start := time.Now()
	res, err = p.WaitForPlateau(context.Background(), newSampler(growing), pod, time.Time{}, 200*time.Millisecond)
	if err == nil || res.Reached {
		t.Fatalf("growing series: reached=%v err=%v, want a timeout", res.Reached, err)
	}
	if !strings.Contains(err.Error(), "infrastructure failure") || !strings.Contains(err.Error(), "slope 240.0 MiB/hour") {
		t.Errorf("timeout error %q does not name the failure and the slope", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("timed out after %s, want about 200ms", time.Since(start))
	}
}

func TestWaitForPlateauHungFetch(t *testing.T) {
	pod := PodRef{Namespace: "ns", Name: "agent"}
	// A kubelet request that never answers, as a stuck node proxy would. Like
	// the real client, it returns when its context ends.
	hung := &ResourceSampler{
		Interval:     time.Millisecond,
		FetchTimeout: time.Hour,
		Pods:         map[PodRef]string{pod: "a"},
		Fetch: func(ctx context.Context, node string) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	start := time.Now()
	_, err := DefaultPlateau.WaitForPlateau(context.Background(), hung, pod, time.Time{}, 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "did not plateau") {
		t.Errorf("hung fetch: error %v, want the plateau timeout", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("returned after %s, want about 100ms", time.Since(start))
	}
	if len(hung.Errors()) == 0 {
		t.Error("the hung fetch was not recorded as an error")
	}

	// A fetch is also bounded on its own, so one hung node cannot stall a poll.
	perFetch := &ResourceSampler{Pods: hung.Pods, Fetch: hung.Fetch, FetchTimeout: 20 * time.Millisecond}
	start = time.Now()
	perFetch.Poll(context.Background())
	if time.Since(start) > time.Second || len(perFetch.Errors()) != 1 {
		t.Errorf("Poll took %s with %d errors, want about 20ms and 1", time.Since(start), len(perFetch.Errors()))
	}
}
