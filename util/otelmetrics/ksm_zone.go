// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

// ZoneCheck is the result of checking cloud.availability_zone on one series of a
// known node against the zone of the object the series describes.
type ZoneCheck int

const (
	ZoneOK ZoneCheck = iota
	// PodZoneDiffers: the pod's zone label applies and the series carries another AZ.
	PodZoneDiffers
	// PodZoneAbsent: the pod's zone label applies and the series carries no AZ.
	PodZoneAbsent
	// NodeZoneDiffers: the node's zone applies and the series carries another AZ.
	NodeZoneDiffers
	// NodeZoneAbsent: the node's zone applies, k8sattributes knew the node, and the
	// series carries no AZ.
	NodeZoneAbsent
)

// CheckSeriesZone checks the AZ of a series that names a known node. nodeZone is
// that node's topology.kubernetes.io/zone label. podZone is the same label of the
// series' pod when the pod is listed and runs on that node, else "". A pod's zone
// label replaces the node's zone, so the node is the reference only when podZone
// is "". nodeKnown reports whether k8sattributes knew the node (the series
// carries k8s.node.uid): only then must a series without its own AZ take the
// node's zone.
func CheckSeriesZone(az string, hasAZ bool, nodeZone, podZone string, nodeKnown bool) ZoneCheck {
	if podZone != "" {
		switch {
		case !hasAZ:
			return PodZoneAbsent
		case az != podZone:
			return PodZoneDiffers
		}
		return ZoneOK
	}
	switch {
	case hasAZ && az != nodeZone:
		return NodeZoneDiffers
	case !hasAZ && nodeZone != "" && nodeKnown:
		return NodeZoneAbsent
	}
	return ZoneOK
}
