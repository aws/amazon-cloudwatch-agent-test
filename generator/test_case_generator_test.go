// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// genMatrix reads generator/resources relative to the working directory, so
// the tests run from the repository root, as the workflow does.
func chdirRepoRoot(t *testing.T) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(".."); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
}

func TestGenMatrixCopiesHelmChartBranch(t *testing.T) {
	chdirRepoRoot(t)
	configs := []testConfig{
		{testDir: "./test/otel/pinned", terraformDir: "terraform/eks/daemon/otel", helmChartBranch: "release-8.0.1"},
		{testDir: "./test/otel/default", terraformDir: "terraform/eks/daemon/otel"},
	}
	rows := genMatrix("eks_daemon", configs, nil, nil, nil)
	if len(rows) == 0 {
		t.Fatal("genMatrix returned no rows")
	}
	seen := map[string]int{}
	for _, row := range rows {
		seen[row.TestDir]++
		want := ""
		if row.TestDir == "./test/otel/pinned" {
			want = "release-8.0.1"
		}
		if row.HelmChartBranch != want {
			t.Errorf("row %q: HelmChartBranch = %q, want %q", row.TestName, row.HelmChartBranch, want)
		}
	}
	for _, c := range configs {
		if seen[c.testDir] == 0 {
			t.Errorf("no rows for %s", c.testDir)
		}
	}
}

func TestMatrixRowHelmChartBranchJSON(t *testing.T) {
	pinned, err := json.Marshal(matrixRow{HelmChartBranch: "release-8.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pinned), `"helmChartBranch":"release-8.0.1"`) {
		t.Errorf("pinned row JSON lacks helmChartBranch: %s", pinned)
	}
	unpinned, err := json.Marshal(matrixRow{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unpinned), "helmChartBranch") {
		t.Errorf("unpinned row JSON should omit helmChartBranch: %s", unpinned)
	}
}
