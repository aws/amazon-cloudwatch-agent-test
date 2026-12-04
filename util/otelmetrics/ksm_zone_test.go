// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckSeriesZone(t *testing.T) {
	for name, tc := range map[string]struct {
		az        string
		hasAZ     bool
		podZone   string
		nodeKnown bool
		want      ZoneCheck
	}{
		"node zone":                                 {az: "a", hasAZ: true, nodeKnown: true, want: ZoneOK},
		"other zone than the node":                  {az: "b", hasAZ: true, nodeKnown: true, want: NodeZoneDiffers},
		"no AZ on a known node":                     {nodeKnown: true, want: NodeZoneAbsent},
		"no AZ, node unknown to k8sattributes":      {want: ZoneOK},
		"pod label replaces a different node zone":  {az: "b", hasAZ: true, podZone: "b", nodeKnown: true, want: ZoneOK},
		"pod label set, series has the node zone":   {az: "a", hasAZ: true, podZone: "b", nodeKnown: true, want: PodZoneDiffers},
		"pod label set, series has no AZ":           {podZone: "b", nodeKnown: true, want: PodZoneAbsent},
		"pod label set, node unknown, series no AZ": {podZone: "b", want: PodZoneAbsent},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, CheckSeriesZone(tc.az, tc.hasAZ, "a", tc.podZone, tc.nodeKnown))
		})
	}
	require.Equal(t, ZoneOK, CheckSeriesZone("", false, "", "", true), "a node without a zone label sets no expectation")
	require.Equal(t, NodeZoneDiffers, CheckSeriesZone("a", true, "", "", true), "an AZ on a series of a node without a zone label")
}
