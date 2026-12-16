// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"bufio"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// TotalRestarts sums container restart counts across the given pods.
func TotalRestarts(pods []corev1.Pod) int32 {
	var total int32
	for _, p := range pods {
		for _, cs := range p.Status.ContainerStatuses {
			total += cs.RestartCount
		}
	}
	return total
}

// badWaitingReasons are container waiting reasons that mean the container
// cannot run.
var badWaitingReasons = map[string]bool{
	"CrashLoopBackOff":           true,
	"ImagePullBackOff":           true,
	"ErrImagePull":               true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
	"InvalidImageName":           true,
	"RunContainerError":          true,
}

// PodHealth is what is wrong with one pod.
type PodHealth struct {
	Pod  PodRef
	Node string
	// Pending is set when the pod is not yet running and nothing else is
	// wrong with it, which may still resolve on its own.
	Pending bool
	// Problems are the pod's problems, including its phase when not running.
	Problems []string
	// LastMemory is the pod's last sampled memory, when known.
	LastMemory string
}

func (h PodHealth) String() string {
	mem := ""
	if h.LastMemory != "" {
		mem = "; last sampled memory " + h.LastMemory
	}
	return fmt.Sprintf("%s on node %s: %s%s", h.Pod, h.Node, strings.Join(h.Problems, "; "), mem)
}

// PodHealthIssues returns, for each pod with a problem, any container
// restart, out-of-memory kill, container that cannot start, or a phase other
// than running. lastMemory, when set, adds the pod's last sampled memory.
// Pods being deleted are skipped.
func PodHealthIssues(pods []corev1.Pod, lastMemory func(PodRef) string) []PodHealth {
	var out []PodHealth
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			// A pod being replaced, for example by a rollout restart.
			continue
		}
		h := PodHealth{Pod: PodRef{Namespace: pod.Namespace, Name: pod.Name}, Node: pod.Spec.NodeName}
		notRunning := false
		switch pod.Status.Phase {
		case corev1.PodRunning, corev1.PodSucceeded:
		default:
			notRunning = true
			h.Problems = append(h.Problems, fmt.Sprintf("phase %s%s", pod.Status.Phase, podConditionDetail(pod)))
		}
		statuses := append(append([]corev1.ContainerStatus(nil), pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
		for _, cs := range statuses {
			if cs.RestartCount > 0 {
				h.Problems = append(h.Problems, fmt.Sprintf("container %s restarted %d times; last terminated: %s",
					cs.Name, cs.RestartCount, terminatedDetail(cs.LastTerminationState.Terminated)))
			}
			if t := cs.State.Terminated; t != nil && t.Reason == "OOMKilled" {
				h.Problems = append(h.Problems, fmt.Sprintf("container %s terminated: %s", cs.Name, terminatedDetail(t)))
			}
			if w := cs.State.Waiting; w != nil && badWaitingReasons[w.Reason] {
				h.Problems = append(h.Problems, fmt.Sprintf("container %s waiting: %s %s", cs.Name, w.Reason, w.Message))
			}
		}
		if len(h.Problems) == 0 {
			continue
		}
		h.Pending = notRunning && pod.Status.Phase == corev1.PodPending && len(h.Problems) == 1
		if lastMemory != nil {
			h.LastMemory = lastMemory(h.Pod)
		}
		out = append(out, h)
	}
	return out
}

// PodHealthProblems is PodHealthIssues as one message per pod.
func PodHealthProblems(pods []corev1.Pod, lastMemory func(PodRef) string) []string {
	var out []string
	for _, h := range PodHealthIssues(pods, lastMemory) {
		out = append(out, h.String())
	}
	return out
}

func terminatedDetail(t *corev1.ContainerStateTerminated) string {
	if t == nil {
		return "unknown"
	}
	return fmt.Sprintf("%s (exit %d) at %s", t.Reason, t.ExitCode, t.FinishedAt.UTC().Format(time.RFC3339))
}

func podConditionDetail(pod corev1.Pod) string {
	for _, c := range pod.Status.Conditions {
		if c.Status != corev1.ConditionTrue && c.Message != "" {
			return fmt.Sprintf(" (%s: %s)", c.Type, c.Message)
		}
	}
	return ""
}

// ExporterRejectionPatterns are agent log lines that mean telemetry was
// rejected or dropped.
var ExporterRejectionPatterns = []string{
	"sending queue is full",
	"Dropping data",
	"Rejecting data",
}

// ExporterRejections returns the log lines that match an
// ExporterRejectionPatterns entry, at most limit of them.
func ExporterRejections(logs string, limit int) []string {
	var out []string
	scanner := bufio.NewScanner(strings.NewReader(logs))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		for _, p := range ExporterRejectionPatterns {
			if strings.Contains(line, p) {
				out = append(out, line)
				break
			}
		}
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// PodContainer names a container of a pod.
type PodContainer struct {
	Pod       PodRef
	Container string
}

// ChartHealth checks every pod in the chart's namespace and the logs of the
// given agent pods.
type ChartHealth struct {
	Clientset kubernetes.Interface
	Namespace string
	// AgentLogs are the agent containers whose logs are scanned for rejections.
	AgentLogs []PodContainer
	// Since bounds the log scan.
	Since time.Time
	// LastMemory, when set, adds each failing pod's last sampled memory.
	LastMemory func(PodRef) string
}

// Problems returns every health problem found; none means healthy.
func (h ChartHealth) Problems(ctx context.Context) ([]string, error) {
	pods, err := h.Clientset.CoreV1().Pods(h.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing pods in %s: %w", h.Namespace, err)
	}
	if len(pods.Items) == 0 {
		return []string{fmt.Sprintf("no pods in namespace %s", h.Namespace)}, nil
	}
	problems := PodHealthProblems(pods.Items, h.LastMemory)
	for _, c := range h.AgentLogs {
		ref := c.Pod
		opts := &corev1.PodLogOptions{Container: c.Container}
		if !h.Since.IsZero() {
			since := metav1.NewTime(h.Since)
			opts.SinceTime = &since
		}
		raw, err := h.Clientset.CoreV1().Pods(ref.Namespace).GetLogs(ref.Name, opts).DoRaw(ctx)
		if err != nil {
			return nil, fmt.Errorf("reading logs of %s: %w", ref, err)
		}
		for _, line := range ExporterRejections(string(raw), 5) {
			problems = append(problems, fmt.Sprintf("%s logged a rejection: %s", ref, line))
		}
	}
	sort.Strings(problems)
	return problems, nil
}
