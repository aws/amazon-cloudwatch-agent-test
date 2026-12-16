// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
)

// Thresholds is a job's checked-in thresholds.json: fixed ceilings, never a
// baseline stored by an earlier run.
//
//	{
//	  "calibrated": false,
//	  "scenarios": {
//	    "objectscale-zero": {
//	      "node-agent": {
//	        "workingSetMedianMiB": {"mean": 96, "cv": 0.02, "ceiling": 101, "gating": false}
//	      }
//	    }
//	  }
//	}
type Thresholds struct {
	// Calibrated is set once the ceilings come from calibration runs. From then
	// on a measured value without a ceiling fails, so a new scenario or metric
	// cannot pass unchecked.
	Calibrated  bool                                       `json:"calibrated"`
	Calibration map[string]any                             `json:"calibration,omitempty"`
	Scenarios   map[string]map[string]map[string]Threshold `json:"scenarios"`
}

// Threshold is the limit on one metric of one role in one scenario.
type Threshold struct {
	Mean    *float64 `json:"mean,omitempty"`
	CV      *float64 `json:"cv,omitempty"`
	Ceiling *float64 `json:"ceiling,omitempty"`
	// Gating false records the value against the ceiling without failing.
	Gating *bool `json:"gating,omitempty"`
	// Basis says where a provisional ceiling comes from, before calibration.
	Basis string `json:"basis,omitempty"`
}

func (t Threshold) gating() bool { return t.Gating == nil || *t.Gating }

// Scenarios is a job's checked-in scenarios.json, next to thresholds.json. A
// scenario whose good configuration needs a fix that is not yet on the branch
// under test is not judged: it runs and reports, but does not fail the job.
// Judged is never inferred from the rendered config.
//
//	{"scenarios": {"objectscale-zero": {"judged": true}}}
type Scenarios struct {
	Scenarios map[string]ScenarioSpec `json:"scenarios"`
}

// ScenarioSpec is one scenario's entry.
type ScenarioSpec struct {
	Judged bool   `json:"judged"`
	Reason string `json:"reason,omitempty"`
}

// LoadThresholds reads a thresholds.json file.
func LoadThresholds(path string) (Thresholds, error) {
	var t Thresholds
	if err := loadJSON(path, &t); err != nil {
		return t, err
	}
	return t, nil
}

// LoadScenarios reads a scenarios.json file.
func LoadScenarios(path string) (Scenarios, error) {
	var s Scenarios
	if err := loadJSON(path, &s); err != nil {
		return s, err
	}
	return s, nil
}

func loadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	return nil
}

// Measurement is one measured value.
type Measurement struct {
	Scenario string  `json:"scenario"`
	Role     string  `json:"role"`
	Metric   string  `json:"metric"`
	Value    float64 `json:"value"`
}

// Check outcomes.
const (
	CheckPass         = "pass"
	CheckFail         = "fail"
	CheckOverReported = "over-ceiling-reported" // over the ceiling, but not gating or not judged
	CheckNoCeiling    = "no-ceiling"            // recorded only; allowed before calibration
)

// CheckResult is the outcome for one measurement.
type CheckResult struct {
	Measurement
	Ceiling *float64 `json:"ceiling,omitempty"`
	Status  string   `json:"status"`
	Detail  string   `json:"detail,omitempty"`
}

// Failed reports whether the result fails the job.
func (r CheckResult) Failed() bool { return r.Status == CheckFail }

// Check compares each measurement with its ceiling. A measurement of a
// scenario missing from scenarios fails: every measured scenario is declared.
func (t Thresholds) Check(measurements []Measurement, scenarios Scenarios) []CheckResult {
	results := make([]CheckResult, 0, len(measurements))
	for _, m := range measurements {
		r := CheckResult{Measurement: m}
		spec, declared := scenarios.Scenarios[m.Scenario]
		limit, hasLimit := t.Scenarios[m.Scenario][m.Role][m.Metric]
		if hasLimit {
			r.Ceiling = limit.Ceiling
		}
		switch {
		case !declared:
			r.Status = CheckFail
			r.Detail = fmt.Sprintf("scenario %q is not in scenarios.json", m.Scenario)
		case !hasLimit || limit.Ceiling == nil:
			if t.Calibrated && spec.Judged {
				r.Status = CheckFail
				r.Detail = "no ceiling in thresholds.json; every measured value needs one once calibrated"
			} else {
				r.Status = CheckNoCeiling
			}
		case m.Value <= *limit.Ceiling:
			r.Status = CheckPass
		default:
			r.Detail = fmt.Sprintf("%.2f is over the ceiling %.2f", m.Value, *limit.Ceiling)
			switch {
			case !limit.gating():
				r.Status = CheckOverReported
				r.Detail += " (not gating)"
			case !spec.Judged:
				r.Status = CheckOverReported
				r.Detail += " (scenario not judged)"
			default:
				r.Status = CheckFail
			}
		}
		results = append(results, r)
	}
	sort.SliceStable(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.Scenario != b.Scenario {
			return a.Scenario < b.Scenario
		}
		if a.Role != b.Role {
			return a.Role < b.Role
		}
		return a.Metric < b.Metric
	})
	return results
}

// StatsMeasurements turns a pod's window statistics into measurements.
func StatsMeasurements(scenario, role string, s WindowStats) []Measurement {
	ms := []Measurement{
		{scenario, role, "workingSetMedianMiB", s.WorkingSetMedianMiB},
		{scenario, role, "workingSetPeakMiB", s.WorkingSetPeakMiB},
		{scenario, role, "rssMedianMiB", s.RSSMedianMiB},
		{scenario, role, "cpuMeanMillicores", s.CPUMeanMillicores},
		{scenario, role, "slopeMiBPerHour", s.SlopeMiBPerHour},
	}
	if s.WorkingSetLimitMiB > 0 {
		ms = append(ms, Measurement{scenario, role, "peakWorkingSetFractionOfLimit", s.PeakFractionOfLimit})
	}
	return ms
}
