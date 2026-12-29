// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServiceInstanceID(t *testing.T) {
	target := map[string]string{"server.address": "10.0.1.2", "server.port": "9100"}
	with := func(extra map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range target {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	container := with(map[string]string{
		"k8s.namespace.name": "default", "k8s.pod.name": "web-0", "k8s.container.name": "nginx",
		"k8s.statefulset.name": "web",
	})
	for _, tc := range []struct {
		name    string
		res     map[string]string
		scraped bool
		wantID  string
		wantOK  bool
	}{
		{"container series", container, true, "default.web-0.nginx", true},
		{"container series of a receiver without a target", container, false, "default.web-0.nginx", true},
		{"pod series without a container", with(map[string]string{"k8s.namespace.name": "default", "k8s.pod.name": "web-0"}), true, "", false},
		{"workload series", with(map[string]string{"k8s.namespace.name": "default", "k8s.deployment.name": "web"}), true, "", false},
		{"InferenceService label", with(map[string]string{"k8s.pod.label.serving.kserve.io/inferenceservice": "llm"}), true, "", false},
		{"node series keeps the target", target, true, "10.0.1.2:9100", true},
		{"namespace series keeps the target", with(map[string]string{"k8s.namespace.name": "default"}), true, "10.0.1.2:9100", true},
		{"IPv6 target", map[string]string{"server.address": "fd00::1", "server.port": "443"}, true, "[fd00::1]:443", true},
		{"node series of a receiver without a target", map[string]string{"k8s.node.name": "n1"}, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, ok := ServiceInstanceID(tc.res, tc.scraped)
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.wantID, id)
		})
	}
}
