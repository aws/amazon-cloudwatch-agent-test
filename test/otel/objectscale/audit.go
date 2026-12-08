// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package objectscale

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Keys that bound service-account tokens add to an audit event's user.extra.
const (
	extraPodName  = "authentication.kubernetes.io/pod-name"
	extraNodeName = "authentication.kubernetes.io/node-name"
)

// ChartServiceAccountPrefix matches the usernames of the chart's service
// accounts in audit events.
const ChartServiceAccountPrefix = "system:serviceaccount:" + ChartNamespace + ":"

// AuditEvent is the part of a Kubernetes audit event the suite reads.
type AuditEvent struct {
	Verb       string `json:"verb"`
	RequestURI string `json:"requestURI"`
	User       struct {
		Username string              `json:"username"`
		Extra    map[string][]string `json:"extra"`
	} `json:"user"`
	ObjectRef *struct {
		Resource  string `json:"resource"`
		APIGroup  string `json:"apiGroup"`
		Namespace string `json:"namespace"`
	} `json:"objectRef"`
}

// ParseAuditEvent parses one audit event as EKS writes it to CloudWatch Logs.
func ParseAuditEvent(message string) (AuditEvent, error) {
	var e AuditEvent
	if err := json.Unmarshal([]byte(message), &e); err != nil {
		return e, fmt.Errorf("parsing audit event: %w", err)
	}
	return e, nil
}

// Attribution summarises, for one service account, whether its audit events
// name the pod and node that made each request.
type Attribution struct {
	Username     string   `json:"username"`
	Events       int      `json:"events"`
	WithPodName  int      `json:"withPodName"`
	WithNodeName int      `json:"withNodeName"`
	PodNames     []string `json:"podNames,omitempty"`
	NodeNames    []string `json:"nodeNames,omitempty"`
	ExtraKeys    []string `json:"extraKeys,omitempty"`
	Examples     []string `json:"examples,omitempty"`
}

// SummarizeAttribution groups events by username.
func SummarizeAttribution(events []AuditEvent) []Attribution {
	type acc struct {
		a                    Attribution
		pods, nodes, extraKs map[string]bool
	}
	byUser := map[string]*acc{}
	for _, e := range events {
		u := byUser[e.User.Username]
		if u == nil {
			u = &acc{a: Attribution{Username: e.User.Username}, pods: map[string]bool{}, nodes: map[string]bool{}, extraKs: map[string]bool{}}
			byUser[e.User.Username] = u
		}
		u.a.Events++
		for k := range e.User.Extra {
			u.extraKs[k] = true
		}
		if v := e.User.Extra[extraPodName]; len(v) > 0 && v[0] != "" {
			u.a.WithPodName++
			u.pods[v[0]] = true
		}
		if v := e.User.Extra[extraNodeName]; len(v) > 0 && v[0] != "" {
			u.a.WithNodeName++
			u.nodes[v[0]] = true
		}
		if len(u.a.Examples) < 3 {
			resource := ""
			if e.ObjectRef != nil {
				resource = strings.TrimPrefix(e.ObjectRef.APIGroup+"/"+e.ObjectRef.Resource, "/")
			}
			u.a.Examples = append(u.a.Examples, fmt.Sprintf("%s %s %s", e.Verb, resource, e.RequestURI))
		}
	}
	out := make([]Attribution, 0, len(byUser))
	for _, u := range byUser {
		u.a.PodNames = sortedKeys(u.pods)
		u.a.NodeNames = sortedKeys(u.nodes)
		u.a.ExtraKeys = sortedKeys(u.extraKs)
		out = append(out, u.a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
