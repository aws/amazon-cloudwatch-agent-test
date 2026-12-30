//go:build integration

// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

// Scope version test validates that the @instrumentation.@version label on DCGM metrics is present
// and looks like a real dcgm-exporter version string. Unlike the gpu package's own version of this
// test, it can't compare against the pod's own image tag: GKE's managed dcgm-exporter image is
// digest-pinned (gke-dcgm-exporter:4.4.1-4.6.0-gke.30@sha256:...) using GKE's own release versioning,
// which doesn't correspond to the dcgm-exporter binary's own self-reported @version
// (e.g. 4.7.0-4.9.0-distroless) -- confirmed empirically, there's no shared string to compare.

package gpu_managed

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDCGMScopeVersion(t *testing.T) {
	t.Parallel()
	results, err := queryCache.Get(context.Background(), "DCGM_FI_DEV_GPU_UTIL")
	require.NoError(t, err, "querying DCGM_FI_DEV_GPU_UTIL")
	require.NotEmpty(t, results, "DCGM_FI_DEV_GPU_UTIL not available (no GPU nodes?)")

	version, ok := results[0].Labels.Instrumentation["@version"]
	require.True(t, ok, "DCGM_FI_DEV_GPU_UTIL missing @instrumentation.@version")
	require.Regexp(t, `^\d+\.\d+\.\d+`, version,
		"DCGM scope version should look like a dcgm-exporter version, got %q", version)
}
