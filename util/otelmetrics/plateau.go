// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"context"
	"fmt"
	"time"
)

// Plateau defines when a pod's working set has settled: across a rolling
// window, it moves by less than MaxSpreadMiB, and the window ends no earlier
// than MinPodAge after the pod started. A measurement taken before then
// would include start-up growth.
type Plateau struct {
	Window       time.Duration
	MaxSpreadMiB float64
	// MinPodAge is the pod age the window may end at, at the earliest. It
	// puts the window at the same point of the pod's life in every run, so the
	// measurement does not move with how fast start-up growth tails off.
	MinPodAge time.Duration
	// Slack is how much later than Window before the newest sample the oldest
	// sample may be and still count as covering the window; set it to the
	// longest expected spacing of samples, since samples are discrete.
	Slack time.Duration
}

// DefaultPlateau is the zero step's plateau: the 5 minutes ending when the
// node agent pod is at least 15 minutes old, with less than 2.5 MiB spread.
// The node agent's working set rises 1-2.5 MiB per 5 minutes for at least its
// first 15 minutes, so a spread rule alone takes the window at a different,
// earlier age in each run, and the later increase and slope checks would
// count the rest of start-up growth against the agent.
var DefaultPlateau = Plateau{Window: 5 * time.Minute, MaxSpreadMiB: 2.5, MinPodAge: 15 * time.Minute, Slack: KubeletStatsInterval}

// PlateauResult is the state of the newest window.
type PlateauResult struct {
	Reached bool
	// Covered is false while the samples do not yet span the window.
	Covered bool
	// OldEnough is false while the window ends before MinPodAge.
	OldEnough       bool
	SpreadMiB       float64
	SlopeMiBPerHour float64
	// Samples are the samples in the newest window.
	Samples []ResourceSample
}

// Evaluate checks the newest window of the samples, which must be in time
// order, of a pod that started at podStart; a zero podStart skips the
// MinPodAge rule.
func (p Plateau) Evaluate(samples []ResourceSample, podStart time.Time) PlateauResult {
	if len(samples) == 0 {
		return PlateauResult{}
	}
	last := samples[len(samples)-1].Time
	start := last.Add(-p.Window)
	var window []ResourceSample
	for _, s := range samples {
		if !s.Time.Before(start) {
			window = append(window, s)
		}
	}
	res := PlateauResult{
		Covered: !samples[0].Time.After(start.Add(p.Slack)),
		Samples: window,
	}
	lo, hi := bytesToMiB(window[0].WorkingSetBytes), bytesToMiB(window[0].WorkingSetBytes)
	points := make([]Point, len(window))
	for i, s := range window {
		v := bytesToMiB(s.WorkingSetBytes)
		if v < lo {
			lo = v
		}
		if v > hi {
			hi = v
		}
		points[i] = Point{Time: s.Time, Value: v}
	}
	res.SpreadMiB = hi - lo
	res.SlopeMiBPerHour = SlopePerHour(points)
	res.OldEnough = podStart.IsZero() || !last.Before(podStart.Add(p.MinPodAge))
	res.Reached = res.Covered && res.OldEnough && len(window) >= 2 && res.SpreadMiB < p.MaxSpreadMiB
	return res
}

// TimeoutError reports a plateau that was not reached in time. It is an
// infrastructure failure: the run cannot be measured, which says nothing yet
// about a regression.
func (p Plateau) TimeoutError(pod PodRef, waited time.Duration, last PlateauResult) error {
	return fmt.Errorf("infrastructure failure: %s working set did not plateau within %s "+
		"(newest %s window: spread %.2f MiB, want < %.2f MiB; slope %.1f MiB/hour; %d samples; pod old enough: %v)",
		pod, waited, p.Window, last.SpreadMiB, p.MaxSpreadMiB, last.SlopeMiBPerHour, len(last.Samples), last.OldEnough)
}

// WaitForPlateau runs the sampler until the working set of pod, which started
// at podStart, reaches the plateau or timeout passes, and returns the newest
// window. On timeout it returns TimeoutError, also when a kubelet request
// hangs, since every request is bounded by the sampler's FetchTimeout and the
// wait by timeout.
func (p Plateau) WaitForPlateau(ctx context.Context, r *ResourceSampler, pod PodRef, podStart time.Time, timeout time.Duration) (PlateauResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	var last PlateauResult
	r.Run(ctx, func() bool {
		last = p.Evaluate(r.Series(pod).Samples, podStart)
		return !last.Reached
	})
	if last.Reached {
		return last, nil
	}
	if err := ctx.Err(); err != nil && err != context.DeadlineExceeded {
		return last, err
	}
	return last, p.TimeoutError(pod, time.Since(start).Round(time.Second), last)
}
