// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// RunSummary records what a load or scale run measured and what it ran, so a
// later run can be compared without reading anything back from this one.
type RunSummary struct {
	Job       string    `json:"job"`
	StartedAt time.Time `json:"startedAt"`
	Cluster   string    `json:"cluster"`
	Region    string    `json:"region"`
	ChartRef  string    `json:"chartRef,omitempty"`
	// ChartCommit is the helm-charts commit that was installed.
	ChartCommit string                 `json:"chartCommit,omitempty"`
	Nodes       map[string]NodeInfo    `json:"nodes,omitempty"`
	Pods        map[string]PodInfo     `json:"pods,omitempty"`
	Steps       map[string]StepSummary `json:"steps,omitempty"`
	Results     []CheckResult          `json:"results,omitempty"`
	Durations   map[string]string      `json:"durations,omitempty"`
	Notes       map[string]any         `json:"notes,omitempty"`
	Failures    []string               `json:"failures,omitempty"`
	mu          sync.Mutex
}

// NodeInfo identifies a node the run used.
type NodeInfo struct {
	Role         string `json:"role,omitempty"`
	InstanceID   string `json:"instanceId,omitempty"`
	InstanceType string `json:"instanceType,omitempty"`
}

// PodInfo identifies a measured pod and the image it ran.
type PodInfo struct {
	Pod         PodRef `json:"pod"`
	Node        string `json:"node"`
	Image       string `json:"image"`
	ImageDigest string `json:"imageDigest,omitempty"`
	// AgeAtMeasurement is the pod's age when its measurement window ended.
	AgeAtMeasurement string `json:"ageAtMeasurement,omitempty"`
	MemoryLimitMiB   int64  `json:"memoryLimitMiB,omitempty"`
}

// StepSummary is the statistics of one step, per role.
type StepSummary struct {
	Roles map[string]WindowStats `json:"roles"`
	// Waited is how long the step waited before its window, e.g. for a plateau.
	Waited string `json:"waited,omitempty"`
}

// NewRunSummary starts a summary.
func NewRunSummary(job, cluster, region string) *RunSummary {
	return &RunSummary{Job: job, Cluster: cluster, Region: region, StartedAt: time.Now().UTC()}
}

// SetStep records a step.
func (s *RunSummary) SetStep(name string, step StepSummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Steps == nil {
		s.Steps = map[string]StepSummary{}
	}
	s.Steps[name] = step
}

// SetDuration records how long a phase took.
func (s *RunSummary) SetDuration(name string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Durations == nil {
		s.Durations = map[string]string{}
	}
	s.Durations[name] = d.Round(time.Second).String()
}

// SetNote records a free-form finding, such as a spike result.
func (s *RunSummary) SetNote(name string, v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Notes == nil {
		s.Notes = map[string]any{}
	}
	s.Notes[name] = v
}

// SetPod records a measured pod.
func (s *RunSummary) SetPod(role string, info PodInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Pods == nil {
		s.Pods = map[string]PodInfo{}
	}
	s.Pods[role] = info
}

// AddFailure records a failure message.
func (s *RunSummary) AddFailure(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Failures = append(s.Failures, msg)
}

// AddResults records threshold check results.
func (s *RunSummary) AddResults(results []CheckResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Results = append(s.Results, results...)
}

// Summary markers bracket the JSON in the job log.
const (
	RunSummaryBegin = "===== RUN SUMMARY BEGIN ====="
	RunSummaryEnd   = "===== RUN SUMMARY END ====="
)

// Write prints the summary between markers to w and, when dir is set, writes
// it to dir/<job>-summary.json.
func (s *RunSummary) Write(w io.Writer, dir string) error {
	s.mu.Lock()
	b, err := json.MarshalIndent(s, "", "  ")
	s.mu.Unlock()
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "%s\n%s\n%s\n", RunSummaryBegin, b, RunSummaryEnd)
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, s.Job+"-summary.json"), b, 0o644)
}

// NodeInfoFrom reads the instance ID from an EKS node's provider ID
// (aws:///ZONE/INSTANCE_ID) and the instance type label.
func NodeInfoFrom(node corev1.Node, role string) NodeInfo {
	info := NodeInfo{Role: role, InstanceType: node.Labels["node.kubernetes.io/instance-type"]}
	if id := node.Spec.ProviderID; strings.HasPrefix(id, "aws://") {
		info.InstanceID = id[strings.LastIndex(id, "/")+1:]
	}
	return info
}

// PodInfoFrom describes a pod's first container: its image, image digest,
// memory limit and age at the given time.
func PodInfoFrom(pod corev1.Pod, at time.Time) PodInfo {
	info := PodInfo{Pod: PodRef{Namespace: pod.Namespace, Name: pod.Name}, Node: pod.Spec.NodeName}
	if len(pod.Spec.Containers) > 0 {
		c := pod.Spec.Containers[0]
		info.Image = c.Image
		if lim, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			info.MemoryLimitMiB = lim.Value() >> 20
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name == c.Name {
				info.ImageDigest = imageDigest(cs.ImageID)
			}
		}
	}
	if pod.Status.StartTime != nil && !at.IsZero() {
		info.AgeAtMeasurement = at.Sub(pod.Status.StartTime.Time).Round(time.Second).String()
	}
	return info
}

func imageDigest(imageID string) string {
	if i := strings.Index(imageID, "sha256:"); i >= 0 {
		return imageID[i:]
	}
	return imageID
}

// PodMemoryLimitBytes sums the memory limits of a pod's containers; 0 when any
// container has none, since the pod then has no pod-level limit.
func PodMemoryLimitBytes(pod corev1.Pod) uint64 {
	var total uint64
	for _, c := range pod.Spec.Containers {
		lim, ok := c.Resources.Limits[corev1.ResourceMemory]
		if !ok {
			return 0
		}
		total += uint64(lim.Value())
	}
	return total
}
