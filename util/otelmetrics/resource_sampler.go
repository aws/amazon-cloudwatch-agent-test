// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"
)

// The resource sampler reads pod-level CPU and memory from the kubelet summary
// API (/api/v1/nodes/NODE/proxy/stats/summary). It does not use the agent's own
// metrics, so an agent that crashes or stops reporting cannot hide its usage.

// PodRef names a pod.
type PodRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func (p PodRef) String() string { return p.Namespace + "/" + p.Name }

// ResourceSample is one pod-level reading from the kubelet summary API.
// Time is the kubelet's stats timestamp, not the time the sample was read.
type ResourceSample struct {
	Time            time.Time `json:"time"`
	WorkingSetBytes uint64    `json:"workingSetBytes"`
	RSSBytes        uint64    `json:"rssBytes"`
	// CPUUsageCoreNanoSeconds is the pod's cumulative CPU time.
	CPUUsageCoreNanoSeconds uint64 `json:"cpuUsageCoreNanoSeconds"`
}

// ResourceSeries is the time-ordered samples of one pod.
type ResourceSeries struct {
	Pod     PodRef           `json:"pod"`
	Samples []ResourceSample `json:"samples"`
	// Repeats counts samples dropped because their stats timestamp repeated.
	Repeats int `json:"repeats"`
}

// Add appends a sample unless its stats timestamp is not newer than the last
// sample's: the kubelet serves cached stats between housekeeping runs, and
// counting the same reading twice would bias medians and sample counts.
func (s *ResourceSeries) Add(sample ResourceSample) bool {
	if n := len(s.Samples); n > 0 && !sample.Time.After(s.Samples[n-1].Time) {
		s.Repeats++
		return false
	}
	s.Samples = append(s.Samples, sample)
	return true
}

// Window returns the samples with from <= Time <= to.
func (s *ResourceSeries) Window(from, to time.Time) []ResourceSample {
	var out []ResourceSample
	for _, sample := range s.Samples {
		if !sample.Time.Before(from) && !sample.Time.After(to) {
			out = append(out, sample)
		}
	}
	return out
}

// CPUMillicores is the mean CPU use between the first and last sample, from
// the change in the cumulative CPU counter. It does not depend on how evenly
// the samples are spaced. A counter that went backwards (a container restart)
// is an error.
func CPUMillicores(samples []ResourceSample) (float64, error) {
	if len(samples) < 2 {
		return 0, fmt.Errorf("need at least 2 samples for CPU, have %d", len(samples))
	}
	first, last := samples[0], samples[len(samples)-1]
	if last.CPUUsageCoreNanoSeconds < first.CPUUsageCoreNanoSeconds {
		return 0, fmt.Errorf("CPU counter went backwards (%d -> %d); the container restarted",
			first.CPUUsageCoreNanoSeconds, last.CPUUsageCoreNanoSeconds)
	}
	elapsed := last.Time.Sub(first.Time)
	if elapsed <= 0 {
		return 0, fmt.Errorf("samples span no time")
	}
	cores := float64(last.CPUUsageCoreNanoSeconds-first.CPUUsageCoreNanoSeconds) / float64(elapsed.Nanoseconds())
	return cores * 1000, nil
}

// ExpectedSamples is the number of samples a window of the given length holds
// at the given interval.
func ExpectedSamples(window, interval time.Duration) int {
	if interval <= 0 {
		return 0
	}
	return int(window / interval)
}

// MinSampleFraction is the share of expected samples a window must hold, after
// repeats are dropped, for its statistics to count.
const MinSampleFraction = 0.9

// CheckSampleCount fails when a window holds fewer than MinSampleFraction of
// the samples it should.
func CheckSampleCount(have int, window, interval time.Duration) error {
	expected := ExpectedSamples(window, interval)
	if float64(have) < MinSampleFraction*float64(expected) {
		return fmt.Errorf("%d samples in a %s window, want at least %.0f%% of %d (one per %s)",
			have, window, MinSampleFraction*100, expected, interval)
	}
	return nil
}

// CheckSampleGaps fails when two consecutive samples are more than maxGap
// apart, which means the sampler stalled or the kubelet stopped refreshing
// the pod's stats.
func CheckSampleGaps(samples []ResourceSample, maxGap time.Duration) error {
	for i := 1; i < len(samples); i++ {
		if gap := samples[i].Time.Sub(samples[i-1].Time); gap > maxGap {
			return fmt.Errorf("%s between samples at %s and %s, want at most %s",
				gap, samples[i-1].Time.UTC().Format(time.RFC3339), samples[i].Time.UTC().Format(time.RFC3339), maxGap)
		}
	}
	return nil
}

// MedianGap is the median spacing of consecutive samples; 0 for fewer than 2.
func MedianGap(samples []ResourceSample) time.Duration {
	if len(samples) < 2 {
		return 0
	}
	gaps := make([]float64, 0, len(samples)-1)
	for i := 1; i < len(samples); i++ {
		gaps = append(gaps, float64(samples[i].Time.Sub(samples[i-1].Time)))
	}
	return time.Duration(Median(gaps))
}

// kubeletSummary is the part of the kubelet summary API response the sampler reads.
type kubeletSummary struct {
	Pods []struct {
		PodRef struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"podRef"`
		CPU *struct {
			Time                 time.Time `json:"time"`
			UsageCoreNanoSeconds *uint64   `json:"usageCoreNanoSeconds"`
		} `json:"cpu"`
		Memory *struct {
			Time            time.Time `json:"time"`
			WorkingSetBytes *uint64   `json:"workingSetBytes"`
			RSSBytes        *uint64   `json:"rssBytes"`
		} `json:"memory"`
	} `json:"pods"`
}

// ParseKubeletSummary returns the pod-level sample of each pod in a kubelet
// summary response that reports both CPU and memory. The memory timestamp is
// the sample time.
func ParseKubeletSummary(body []byte) (map[PodRef]ResourceSample, error) {
	var summary kubeletSummary
	if err := json.Unmarshal(body, &summary); err != nil {
		return nil, fmt.Errorf("parsing kubelet summary: %w", err)
	}
	out := make(map[PodRef]ResourceSample, len(summary.Pods))
	for _, p := range summary.Pods {
		if p.CPU == nil || p.CPU.UsageCoreNanoSeconds == nil || p.Memory == nil || p.Memory.WorkingSetBytes == nil {
			continue
		}
		sample := ResourceSample{
			Time:                    p.Memory.Time,
			WorkingSetBytes:         *p.Memory.WorkingSetBytes,
			CPUUsageCoreNanoSeconds: *p.CPU.UsageCoreNanoSeconds,
		}
		if p.Memory.RSSBytes != nil {
			sample.RSSBytes = *p.Memory.RSSBytes
		}
		out[PodRef{Namespace: p.PodRef.Namespace, Name: p.PodRef.Name}] = sample
	}
	return out, nil
}

// SummaryFetcher returns the kubelet summary API response of a node.
type SummaryFetcher func(ctx context.Context, node string) ([]byte, error)

// KubeletSummaryFetcher reads the summary through the API server's node proxy.
func KubeletSummaryFetcher(clientset kubernetes.Interface) SummaryFetcher {
	return func(ctx context.Context, node string) ([]byte, error) {
		return clientset.CoreV1().RESTClient().Get().
			AbsPath("/api/v1/nodes", node, "proxy", "stats", "summary").
			DoRaw(ctx)
	}
}

// ResourceSampler polls the kubelet summary of a set of nodes on a fixed
// ticker and records the pods it is told to watch.
type ResourceSampler struct {
	Fetch SummaryFetcher
	// Interval is the poll period; DefaultPollInterval when zero.
	Interval time.Duration
	// FetchTimeout bounds each kubelet summary request; DefaultFetchTimeout
	// when zero. Node-proxy requests have no server-side timeout.
	FetchTimeout time.Duration
	// Pods maps each watched pod to the node it runs on.
	Pods map[PodRef]string

	mu     sync.Mutex
	series map[PodRef]*ResourceSeries
	errs   []error
}

// KubeletStatsInterval bounds how often the kubelet refreshes a pod's stats.
// The kubelet runs cAdvisor housekeeping every 10 s, backing off to 15 s for
// containers that change little, and cAdvisor adds up to 100% random jitter
// to each interval, so a pod's stats timestamp advances every 10-30 s.
const KubeletStatsInterval = 30 * time.Second

// DefaultPollInterval is how often the sampler reads the kubelet summary:
// often enough to see each stats refresh, whose timing is not on a grid.
const DefaultPollInterval = 5 * time.Second

// DefaultFetchTimeout bounds one kubelet summary request.
const DefaultFetchTimeout = 10 * time.Second

// Poll reads every node once and records one sample per watched pod.
func (r *ResourceSampler) Poll(ctx context.Context) {
	nodes := map[string]struct{}{}
	for _, node := range r.Pods {
		nodes[node] = struct{}{}
	}
	timeout := r.FetchTimeout
	if timeout <= 0 {
		timeout = DefaultFetchTimeout
	}
	for node := range nodes {
		fetchCtx, cancel := context.WithTimeout(ctx, timeout)
		body, err := r.Fetch(fetchCtx, node)
		cancel()
		if err != nil {
			r.recordErr(fmt.Errorf("node %s: %w", node, err))
			continue
		}
		samples, err := ParseKubeletSummary(body)
		if err != nil {
			r.recordErr(fmt.Errorf("node %s: %w", node, err))
			continue
		}
		r.mu.Lock()
		for pod, podNode := range r.Pods {
			if podNode != node {
				continue
			}
			sample, ok := samples[pod]
			if !ok {
				continue
			}
			if r.series == nil {
				r.series = map[PodRef]*ResourceSeries{}
			}
			s := r.series[pod]
			if s == nil {
				s = &ResourceSeries{Pod: pod}
				r.series[pod] = s
			}
			s.Add(sample)
		}
		r.mu.Unlock()
	}
}

// Run polls every Interval until ctx is done or onSample returns false.
// onSample runs after each poll.
func (r *ResourceSampler) Run(ctx context.Context, onSample func() bool) {
	interval := r.Interval
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		r.Poll(ctx)
		if onSample != nil && !onSample() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Series returns a copy of the series of a pod.
func (r *ResourceSampler) Series(pod PodRef) ResourceSeries {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.series[pod]
	if s == nil {
		return ResourceSeries{Pod: pod}
	}
	out := *s
	out.Samples = append([]ResourceSample(nil), s.Samples...)
	return out
}

// Errors returns the fetch and parse errors seen so far.
func (r *ResourceSampler) Errors() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]error(nil), r.errs...)
}

func (r *ResourceSampler) recordErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, err)
}

// WindowStats summarises one pod's samples over a measurement window.
type WindowStats struct {
	Samples              int     `json:"samples"`
	WorkingSetMedianMiB  float64 `json:"workingSetMedianMiB"`
	WorkingSetPeakMiB    float64 `json:"workingSetPeakMiB"`
	RSSMedianMiB         float64 `json:"rssMedianMiB"`
	CPUMeanMillicores    float64 `json:"cpuMeanMillicores"`
	SlopeMiBPerHour      float64 `json:"slopeMiBPerHour"`
	WindowStart          string  `json:"windowStart"`
	WindowEnd            string  `json:"windowEnd"`
	WorkingSetLimitMiB   float64 `json:"workingSetLimitMiB,omitempty"`
	PeakFractionOfLimit  float64 `json:"peakFractionOfLimit,omitempty"`
	RepeatedStatsDropped int     `json:"repeatedStatsDropped"`
	MedianSampleGap      string  `json:"medianSampleGap"`
}

// Summarize computes WindowStats over the samples. limitBytes is the pod's
// memory limit, or 0 when it has none.
func Summarize(samples []ResourceSample, limitBytes uint64) (WindowStats, error) {
	if len(samples) < 2 {
		return WindowStats{}, fmt.Errorf("need at least 2 samples, have %d", len(samples))
	}
	ws := make([]float64, len(samples))
	rss := make([]float64, len(samples))
	points := make([]Point, len(samples))
	var peak float64
	for i, s := range samples {
		ws[i] = bytesToMiB(s.WorkingSetBytes)
		rss[i] = bytesToMiB(s.RSSBytes)
		points[i] = Point{Time: s.Time, Value: ws[i]}
		if ws[i] > peak {
			peak = ws[i]
		}
	}
	cpu, err := CPUMillicores(samples)
	if err != nil {
		return WindowStats{}, err
	}
	stats := WindowStats{
		Samples:             len(samples),
		WorkingSetMedianMiB: Median(ws),
		WorkingSetPeakMiB:   peak,
		RSSMedianMiB:        Median(rss),
		CPUMeanMillicores:   cpu,
		SlopeMiBPerHour:     SlopePerHour(points),
		WindowStart:         samples[0].Time.UTC().Format(time.RFC3339),
		WindowEnd:           samples[len(samples)-1].Time.UTC().Format(time.RFC3339),
		MedianSampleGap:     MedianGap(samples).String(),
	}
	if limitBytes > 0 {
		stats.WorkingSetLimitMiB = bytesToMiB(limitBytes)
		stats.PeakFractionOfLimit = peak / stats.WorkingSetLimitMiB
	}
	return stats, nil
}

func bytesToMiB(b uint64) float64 { return float64(b) / (1 << 20) }

// Point is one value of a time series.
type Point struct {
	Time  time.Time
	Value float64
}

// Median of the values; 0 for none.
func Median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

// SlopePerHour is the least-squares slope of the points in value units per
// hour; 0 for fewer than 2 points or no time span.
func SlopePerHour(points []Point) float64 {
	if len(points) < 2 {
		return 0
	}
	t0 := points[0].Time
	var sumX, sumY float64
	for _, p := range points {
		sumX += p.Time.Sub(t0).Hours()
		sumY += p.Value
	}
	n := float64(len(points))
	meanX, meanY := sumX/n, sumY/n
	var num, den float64
	for _, p := range points {
		dx := p.Time.Sub(t0).Hours() - meanX
		num += dx * (p.Value - meanY)
		den += dx * dx
	}
	if den == 0 {
		return 0
	}
	return num / den
}
