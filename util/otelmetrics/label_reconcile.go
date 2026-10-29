// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// AttributeDenylist is the unconditional removal configuration of an
// awsattributelimit processor, plus its attribute cap.
type AttributeDenylist struct {
	Prefixes  []string
	Keys      map[string]struct{}
	MaxTotal  int
	Processor string
}

// ParseAttributeDenylist reads the awsattributelimit processor from a rendered
// collector configuration. It returns an error if the configuration has no such
// processor or more than one, because the expectation would then be ambiguous.
func ParseAttributeDenylist(otelConfigYAML string) (AttributeDenylist, error) {
	var cfg struct {
		Processors map[string]struct {
			Prefixes []string `yaml:"unconditional_removal_prefixes"`
			Keys     []string `yaml:"unconditional_removal_keys"`
			MaxTotal int      `yaml:"max_total_attributes"`
		} `yaml:"processors"`
	}
	if err := yaml.Unmarshal([]byte(otelConfigYAML), &cfg); err != nil {
		return AttributeDenylist{}, fmt.Errorf("parsing collector configuration: %w", err)
	}
	var names []string
	for name := range cfg.Processors {
		if name == "awsattributelimit" || strings.HasPrefix(name, "awsattributelimit/") {
			names = append(names, name)
		}
	}
	if len(names) != 1 {
		return AttributeDenylist{}, fmt.Errorf("want exactly one awsattributelimit processor, found %d: %v", len(names), names)
	}
	p := cfg.Processors[names[0]]
	d := AttributeDenylist{
		Prefixes:  p.Prefixes,
		Keys:      make(map[string]struct{}, len(p.Keys)),
		MaxTotal:  p.MaxTotal,
		Processor: names[0],
	}
	for _, k := range p.Keys {
		d.Keys[k] = struct{}{}
	}
	return d, nil
}

// Denies reports whether the processor removes the resource attribute key,
// using the same exact-key-then-prefix rule as the processor itself.
func (d AttributeDenylist) Denies(key string) bool {
	if _, ok := d.Keys[key]; ok {
		return true
	}
	for _, p := range d.Prefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// AtCap reports whether a series is at the processor's attribute cap, where
// tier-based removal can explain a missing attribute. The count matches the
// processor's: resource, scope and datapoint attributes. Keys the backend
// synthesises (the @-prefixed scope name and version, and __x__ datapoint keys)
// are not attributes and are excluded.
func (d AttributeDenylist) AtCap(labels MetricLabels) bool {
	if d.MaxTotal <= 0 {
		return false
	}
	n := len(labels.Resource)
	for k := range labels.Instrumentation {
		if !strings.HasPrefix(k, "@") {
			n++
		}
	}
	for k := range labels.Datapoint {
		if !(strings.HasPrefix(k, "__") && strings.HasSuffix(k, "__")) {
			n++
		}
	}
	return n >= d.MaxTotal
}

// LabelDiff is the result of reconciling an object's Kubernetes labels with the
// resource attributes on one series.
type LabelDiff struct {
	Checked    int      // labels expected on the series
	Missing    []string // expected but absent
	Mismatched []string // present with a different value, as "key: got, want"
	Leaked     []string // denied but present
}

// OK reports whether the series matched the object exactly.
func (l LabelDiff) OK() bool {
	return len(l.Missing) == 0 && len(l.Mismatched) == 0 && len(l.Leaked) == 0
}

// ReconcileLabels compares an object's labels with the attributes under prefix
// (for example "k8s.node.label.") in resource. Every label the denylist does not
// match must arrive with the same value, and every label it matches must not.
// Empty-valued labels are skipped, because PromQL drops empty label values.
func ReconcileLabels(objectLabels, resource map[string]string, prefix string, d AttributeDenylist) LabelDiff {
	var diff LabelDiff
	for k, want := range objectLabels {
		attr := prefix + k
		got, present := resource[attr]
		if d.Denies(attr) {
			if present {
				diff.Leaked = append(diff.Leaked, k)
			}
			continue
		}
		if want == "" {
			continue
		}
		diff.Checked++
		switch {
		case !present:
			diff.Missing = append(diff.Missing, k)
		case got != want:
			diff.Mismatched = append(diff.Mismatched, fmt.Sprintf("%s: got %q, want %q", k, got, want))
		}
	}
	sort.Strings(diff.Missing)
	sort.Strings(diff.Mismatched)
	sort.Strings(diff.Leaked)
	return diff
}

// Attributes no denylist entry may remove. Two other copies hold the same list;
// keep the three in step: protectedResourceKeys and protectedPrefixes in
// processor/awsattributelimitprocessor/tiers.go of
// amazon-contributing/opentelemetry-collector-contrib, and the helm-charts render
// test prometheus_attribute_shape.sh.
var (
	// The processor's protected keys and prefixes, plus label keys kept on purpose.
	// Unconditional removal runs before the processor's protection, so a denylist
	// entry would override it.
	NeverDeniedKeys = []string{
		"k8s.cluster.name", "k8s.node.name", "k8s.pod.name", "k8s.pod.uid", "k8s.namespace.name",
		"k8s.container.name", "k8s.deployment.name", "k8s.statefulset.name", "k8s.daemonset.name",
		"k8s.replicaset.name", "k8s.job.name", "k8s.cronjob.name", "k8s.workload.name",
		"k8s.workload.type", "neurondevice", "neuroncore", "efa.device", "aws.efa.eni.id",
		"volume_id", "instance_id", "k8s.pod.label.app.kubernetes.io/name",
		"k8s.pod.label.app.kubernetes.io/instance", "k8s.pod.label.app.kubernetes.io/component",
		"k8s.component.name",
		// Kept on purpose inside a label domain the denylist partly removes, so widening an entry to the domain fails.
		"k8s.node.label.kubernetes.io/os", "k8s.node.label.kubernetes.io/arch",
		"k8s.node.label.eks.amazonaws.com/nodegroup", "k8s.node.label.eks.amazonaws.com/capacityType",
		"k8s.node.label.karpenter.sh/nodepool", "k8s.node.label.karpenter.sh/capacity-type",
		"k8s.node.label.karpenter.k8s.aws/ec2nodeclass",
	}
	NeverDeniedPrefixes = []string{"cloud.", "host.", "hw."}
)

// NeverDeniedViolations lists each denylist entry that would remove a never-denied attribute.
func (d AttributeDenylist) NeverDeniedViolations() []string {
	var out []string
	for _, key := range NeverDeniedKeys {
		if _, ok := d.Keys[key]; ok {
			out = append(out, fmt.Sprintf("key %q", key))
		}
		for _, p := range d.Prefixes {
			if strings.HasPrefix(key, p) {
				out = append(out, fmt.Sprintf("prefix %q removes %q", p, key))
			}
		}
	}
	for _, protected := range NeverDeniedPrefixes {
		for key := range d.Keys {
			if strings.HasPrefix(key, protected) {
				out = append(out, fmt.Sprintf("key %q is under %q", key, protected))
			}
		}
		for _, p := range d.Prefixes {
			if strings.HasPrefix(p, protected) || strings.HasPrefix(protected, p) {
				out = append(out, fmt.Sprintf("prefix %q overlaps %q", p, protected))
			}
		}
	}
	sort.Strings(out)
	return out
}

// ObjectReconciliation is the result of reconciling every series of a set of
// Kubernetes objects. An object passes if any one of its series reconciles,
// because a label change or a collector restart leaves an older series inside
// the query lookback window next to the current one. That churn explains a
// missing or changed label, but not a denied label that is present, so a leak
// on any series fails the object, whatever its other series show.
type ObjectReconciliation struct {
	Objects  int                  // objects with at least one series
	Labels   int                  // labels checked, counted once per passing object
	AtCap    int                  // series at the attribute cap
	Failed   map[string]LabelDiff // failed objects, with a leaking series if any, else their closest series
	CapOnly  []string             // objects whose only unreconciled series are at the cap and lack only expected labels, sorted
	Required int                  // objects that must have a series
	NoSeries []string             // required objects with no series at all, sorted
}

// ReconcileObjects groups series by object and reconciles each. objectOf returns the
// object key and its Kubernetes labels, or false for a series of an unknown object.
// Every key in required must have at least one series, at the cap or below it.
//
// At the attribute cap, tier-based removal can explain a missing label, but not a
// denied label that is present or a value that differs. So a series at the cap
// with a leak or a mismatch fails like any other series, and one that only lacks
// expected labels proves nothing. An object with no reconciled series and no
// failed series below that bar is listed in CapOnly, not passed.
func ReconcileObjects(results []MetricResult, objectOf func(MetricLabels) (string, map[string]string, bool),
	required []string, prefix string, d AttributeDenylist) ObjectReconciliation {
	out := ObjectReconciliation{Failed: map[string]LabelDiff{}, Required: len(required)}
	passed := map[string]int{} // labels checked on the object's first reconciled series
	leaked := map[string]LabelDiff{}
	hasSeries := map[string]bool{}
	capLimited := map[string]bool{}
	for _, r := range results {
		key, labels, ok := objectOf(r.Labels)
		if !ok {
			continue
		}
		hasSeries[key] = true
		atCap := d.AtCap(r.Labels)
		if atCap {
			out.AtCap++
		}
		diff := ReconcileLabels(labels, r.Labels.Resource, prefix, d)
		if len(diff.Leaked) > 0 {
			if cur, seen := leaked[key]; !seen || len(diff.Leaked) > len(cur.Leaked) {
				leaked[key] = diff
			}
			continue
		}
		if _, ok := passed[key]; ok {
			continue
		}
		if diff.OK() {
			passed[key] = diff.Checked
			delete(out.Failed, key)
			continue
		}
		if atCap && len(diff.Mismatched) == 0 {
			capLimited[key] = true
			continue
		}
		if cur, seen := out.Failed[key]; !seen || diff.problems() < cur.problems() {
			out.Failed[key] = diff
		}
	}
	for key, diff := range leaked {
		delete(passed, key)
		out.Failed[key] = diff
	}
	for _, checked := range passed {
		out.Labels += checked
	}
	for key := range capLimited {
		_, didPass := passed[key]
		if _, failed := out.Failed[key]; !didPass && !failed {
			out.CapOnly = append(out.CapOnly, key)
		}
	}
	sort.Strings(out.CapOnly)
	out.Objects = len(passed) + len(out.Failed) + len(out.CapOnly)
	for _, key := range required {
		if !hasSeries[key] {
			out.NoSeries = append(out.NoSeries, key)
		}
	}
	sort.Strings(out.NoSeries)
	return out
}

// PollFailures is what repeated reconciliation passes over the same objects prove.
type PollFailures struct {
	// Leaked holds the objects with a denied label present in any pass, with the diff of the
	// first such pass. Churn cannot explain a leak, so a later clean pass does not clear it.
	Leaked map[string]LabelDiff
	// Persistent holds the other objects that failed every pass, sorted: a missing or changed
	// label, only unverifiable series at the cap, or no series. Another pass can still clear them.
	Persistent []string
}

// NewPollFailures reduces the passes of a poll, in order, to the failures that churn cannot explain.
func NewPollFailures(passes []ObjectReconciliation) PollFailures {
	out := PollFailures{Leaked: map[string]LabelDiff{}}
	var persistent map[string]bool
	for i, pass := range passes {
		for key, diff := range pass.Failed {
			if _, seen := out.Leaked[key]; !seen && len(diff.Leaked) > 0 {
				out.Leaked[key] = diff
			}
		}
		failed := pass.failedObjects()
		if i == 0 {
			persistent = failed
			continue
		}
		for key := range persistent {
			if !failed[key] {
				delete(persistent, key)
			}
		}
	}
	for _, key := range SortedKeys(persistent) {
		if _, leaked := out.Leaked[key]; !leaked {
			out.Persistent = append(out.Persistent, key)
		}
	}
	return out
}

// failedObjects returns the objects that failed the pass: a series that did not reconcile,
// only unverifiable series at the attribute cap, or a required object with no series.
func (r ObjectReconciliation) failedObjects() map[string]bool {
	failed := make(map[string]bool, len(r.Failed)+len(r.CapOnly)+len(r.NoSeries))
	for key := range r.Failed {
		failed[key] = true
	}
	for _, key := range r.CapOnly {
		failed[key] = true
	}
	for _, key := range r.NoSeries {
		failed[key] = true
	}
	return failed
}

func (l LabelDiff) problems() int {
	return len(l.Missing) + len(l.Mismatched) + len(l.Leaked)
}
