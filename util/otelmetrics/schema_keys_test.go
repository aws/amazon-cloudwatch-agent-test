// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWorkloadImplies(t *testing.T) {
	implies := WorkloadImplies()
	for _, tc := range []struct {
		key  string
		want []string
	}{
		{"k8s.deployment.name", WorkloadKeys},
		{"k8s.cronjob.name", WorkloadKeys},
		{"k8s.workload.name", []string{"k8s.workload.type"}},
		{"k8s.workload.type", []string{"k8s.workload.name"}},
		{"k8s.pod.name", nil},
	} {
		require.ElementsMatch(t, tc.want, implies[tc.key], tc.key)
	}
	require.Len(t, implies, len(OwnerKindKeys)+len(WorkloadKeys))
}

func TestWithout(t *testing.T) {
	keys := []string{"a", "b", "c"}
	for _, tc := range []struct {
		removed []string
		want    []string
	}{
		{nil, []string{"a", "b", "c"}},
		{[]string{"b"}, []string{"a", "c"}},
		{[]string{"c", "a", "x"}, []string{"b"}},
		{[]string{"a", "b", "c"}, nil},
	} {
		require.Equal(t, tc.want, Without(keys, tc.removed...), "removed %v", tc.removed)
	}
	require.Equal(t, []string{"a", "b", "c"}, keys, "the input is not changed")
}
