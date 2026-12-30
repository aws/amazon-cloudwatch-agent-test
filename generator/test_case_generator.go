// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/mitchellh/mapstructure"
	"golang.org/x/exp/slices"
)

type matrixRow struct {
	TestName            string `json:"testName"`
	TestDir             string `json:"test_dir"`
	Os                  string `json:"os"`
	Family              string `json:"family"`
	TestType            string `json:"testType"`
	Arc                 string `json:"arc"`
	InstanceType        string `json:"instanceType"`
	Ami                 string `json:"ami"`
	BinaryName          string `json:"binaryName"`
	Username            string `json:"username"`
	InstallAgentCommand string `json:"installAgentCommand"`
	AgentStartCommand   string `json:"agentStartCommand"`
	CaCertPath          string `json:"caCertPath"`
	ValuesPerMinute     int    `json:"values_per_minute"` // Number of metrics to be sent or number of log lines to write
	K8sVersion          string `json:"k8sVersion"`
	Nodes               int    `json:"nodes"`
	DeploymentStrategy  string `json:"deploymentStrategy"`
	TerraformDir        string `json:"terraform_dir"`
	UseSSM              bool   `json:"useSSM"`
	ExcludedTests       string `json:"excludedTests"`
	MetadataEnabled     string `json:"metadataEnabled"`
	MaxAttempts         int    `json:"max_attempts"`
	SELinuxBranch       string `json:"selinux_branch"`
	WIP                 bool   `json:"wip,omitempty"` // Work In Progress - failures won't block CI
	TestMode            string `json:"test_mode,omitempty"`
}

type testConfig struct {
	// this gives more flexibility to define terraform dir when there should be a different set of terraform files
	// e.g. statsd can have a multiple terraform module sets for difference test scenarios (ecs, eks or ec2)
	testDir       string
	terraformDir  string
	instanceType  string
	ami           string
	k8sVersion    string
	runMockServer bool
	selinuxBranch string
	// define target matrix field as set(s)
	// empty map means a testConfig will be created with a test entry for each entry from *_test_matrix.json
	targets map[string]map[string]struct{}
	// excludedOs allows excluding specific OSes from the test
	excludedOs map[string]struct{}
	// maxAttempts limits the number of times a test will be run.
	maxAttempts int
	// instanceTypeByArch allows specifying different instance types based on architecture
	instanceTypeByArch map[string]string
	// excludedTests is a comma-separated list of test names to exclude (e.g., "diskioinstancestore,diskioebs")
	excludedTests string
	// wip marks test as Work In Progress - failures won't block CI
	wip bool
	// testMode is passed to the terraform test_mode variable
	testMode string
}

const (
	testTypeKeyEc2Linux   = "ec2_linux"
	testTypeKeyEc2SELinux = "ec2_selinux"
)

// you can't have a const map in golang
var testTypeToTestConfig = map[string][]testConfig{
	"aks": {
		{testDir: "./test/azure/aks", terraformDir: "terraform/azure/aks", testMode: "otlp"},
		{testDir: "./test/azure/aks/containerinsights", terraformDir: "terraform/azure/aks", testMode: "containerinsights"},
	},
	"gke": {
		{testDir: "./test/gcp/gke", terraformDir: "terraform/gcp/gke"},
		// Port of the EKS test/otel/standard checks (kube-state-metrics first). wip until it has two
		// clean runs in a row.
		{testDir: "./test/gcp/gke/standard", terraformDir: "terraform/gcp/gke", wip: true},
		// Ports of EKS's test/otel/filters and test/otel/attr_limit. wip until each has two clean runs
		// in a row, same bar as the standard suite above.
		{testDir: "./test/gcp/gke/filters", terraformDir: "terraform/gcp/gke", wip: true},
		{testDir: "./test/gcp/gke/attr_limit", terraformDir: "terraform/gcp/gke", wip: true},
		// Ports of the EKS test/otel/gpu_filters, gpu and gpu_dra checks. wip until each has two clean
		// runs in a row.
		{testDir: "./test/gcp/gke/gpu_filters", terraformDir: "terraform/gcp/gke", wip: true},
		{testDir: "./test/gcp/gke/gpu", terraformDir: "terraform/gcp/gke", wip: true},
		{testDir: "./test/gcp/gke/gpu_dra", terraformDir: "terraform/gcp/gke", wip: true},
		// GKE's own auto-managed driver path (gpu-driver-version=default), as opposed to the three
		// suites above, which all self-install the driver via cos-gpu-installer. wip until it has two
		// clean runs in a row.
		{testDir: "./test/gcp/gke/gpu_managed", terraformDir: "terraform/gcp/gke", wip: true},
		{testDir: "./test/gcp/gke/gpu_operator", terraformDir: "terraform/gcp/gke", wip: true},
	},
	"ec2_gpu": {
		{testDir: "./test/nvidia_gpu"},
	},
	"ec2_efa": {
		{testDir: "./test/efa_ec2", terraformDir: "terraform/ec2/efa"},
	},
	"ec2_linux_wd": {
		{testDir: "./test/workload_discovery"},
	},
	"ec2_linux_wd_nvidia": {
		{testDir: "./test/workload_discovery"},
	},
	"ec2_linux_onprem": {
		{testDir: "./test/cloudwatchlogs"},
		{testDir: "./test/otel_collect/linux/otlp"},
		{testDir: "./test/otel_collect/linux/profiles"},
		{testDir: "./test/otel_collect/linux/host_metrics"},
		{testDir: "./test/otel_collect/linux/prometheus"},
	},
	testTypeKeyEc2Linux: {
		{testDir: "./test/ca_bundle"},
		{testDir: "./test/cloudwatchlogs"},
		{
			testDir: "./test/log_state/logfile",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir: "./test/log_state/journald",
			targets: map[string]map[string]struct{}{"os": {"al2": {}, "al2023": {}}},
		},
		{
			testDir: "./test/feature/linux/journald_logs",
			targets: map[string]map[string]struct{}{"os": {"al2": {}, "al2023": {}}},
		},
		{
			testDir: "./test/log_placeholders",
			targets: map[string]map[string]struct{}{"os": {"al2023": {}}},
		},
		{
			testDir: "./test/metrics_number_dimension",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir:     "./test/emf_concurrent",
			targets:     map[string]map[string]struct{}{"os": {"al2": {}}},
			maxAttempts: 1,
		},
		{
			testDir:     "./test/emf_prometheus",
			targets:     map[string]map[string]struct{}{"os": {"al2": {}}},
			maxAttempts: 2,
		},
		{testDir: "./test/entity_metrics_benchmark"},
		{
			testDir: "./test/metric_value_benchmark",
			instanceTypeByArch: map[string]string{
				"amd64": "i3en.large",
				"arm64": "i4g.large",
			},
		},
		{testDir: "./test/run_as_user"},
		{testDir: "./test/collection_interval"},
		{testDir: "./test/metric_dimension"},
		{testDir: "./test/restart"},
		{testDir: "./test/xray"},
		{testDir: "./test/otlp"},
		{
			testDir:    "./test/otel_collect/database_insights",
			excludedOs: map[string]struct{}{"ol8": {}, "ubuntu-25": {}},
		},
		{
			// Builds pg_store_plans from source, so it runs on one distribution per package manager family
			// that the existing DBI test covers, instead of the whole OS matrix.
			testDir: "./test/otel_collect/database_insights_plans",
			targets: map[string]map[string]struct{}{"os": {"al2023": {}, "ubuntu-24": {}}, "arc": {"amd64": {}}},
		},
		{testDir: "./test/otel_collect/linux/host_metrics"},
		{testDir: "./test/otel_collect/linux/otlp"},
		{testDir: "./test/otel_collect/linux/profiles"},
		{
			testDir:    "./test/otel_collect/linux/prometheus",
			excludedOs: map[string]struct{}{"rhel8": {}, "ol8": {}, "sles-15": {}},
		},
		{
			testDir: "./test/acceptance",
			targets: map[string]map[string]struct{}{"os": {"ubuntu-20.04": {}}},
		},
		// skipping FIPS test as the test cannot be verified
		// neither ssh nor SSM works after a reboot once FIPS is enabled
		//{
		//	testDir: "./test/fips",
		//	targets: map[string]map[string]struct{}{"os": {"rhel8": {}}},
		//},
		{
			testDir: "./test/lvm",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir: "./test/proxy",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir: "./test/https_proxy",
			targets: map[string]map[string]struct{}{"os": {"al2": {}, "al2023": {}}},
		},
		{
			testDir: "./test/ssl_cert",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir:      "./test/userdata",
			terraformDir: "terraform/ec2/userdata",
			targets:      map[string]map[string]struct{}{"os": {"ol9": {}}},
		},
		{
			testDir:      "./test/credentials_file",
			terraformDir: "terraform/ec2/creds",
			targets:      map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir: "./test/amp",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
		{
			testDir: "./test/histograms",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
		{
			testDir: "./test/agent_otel_merging",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
		{
			testDir:      "./test/assume_role",
			terraformDir: "terraform/ec2/assume_role",
			targets:      map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir:      "./test/credential_chain",
			terraformDir: "terraform/ec2/assume_role",
			targets:      map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir: "./test/detailed_metrics",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
		{
			testDir: "./test/otlp",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
		{
			testDir: "./test/dualstack_endpoint",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
		{
			testDir: "./test/ssm_document",
			excludedOs: map[string]struct{}{
				"rocky-linux-8-withoutSSM": {},
				"debian-12-withoutSSM":     {},
				"debian-13-withoutSSM":     {},
			},
		},
		{
			testDir: "./test/system_metrics/enabled",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
			wip:     true,
		},
		{
			testDir: "./test/system_metrics/disabled",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
		{
			testDir: "./test/app_signals_service_events",
			targets: map[string]map[string]struct{}{"os": {"al2023": {}}, "arc": {"amd64": {}}},
		},
	},
	testTypeKeyEc2SELinux: {
		{testDir: "./test/ca_bundle"},
		{testDir: "./test/cloudwatchlogs"},
		{
			testDir: "./test/log_state/journald",
			targets: map[string]map[string]struct{}{"os": {"al2": {}, "al2023": {}}},
		},
		{
			testDir: "./test/feature/linux/journald_logs",
			targets: map[string]map[string]struct{}{"os": {"al2": {}, "al2023": {}}},
		},
		{
			testDir: "./test/metrics_number_dimension",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir:     "./test/emf_concurrent",
			targets:     map[string]map[string]struct{}{"os": {"al2": {}}},
			maxAttempts: 1,
		},
		{
			testDir:     "./test/emf_prometheus",
			maxAttempts: 2,
		},
		//{testDir: "./test/metric_value_benchmark"}, // Skipping test until it is fixed!
		{testDir: "./test/run_as_user"},
		{testDir: "./test/collection_interval"},
		{testDir: "./test/metric_dimension"},
		{testDir: "./test/restart"},
		{testDir: "./test/xray"},
		{testDir: "./test/selinux_negative_test"},
		//{testDir: "./test/otlp"}, // Skipping test until it is fixed!
		{
			testDir: "./test/lvm",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir: "./test/proxy",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir: "./test/ssl_cert",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir:      "./test/credentials_file",
			terraformDir: "terraform/ec2/creds",
			targets:      map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir: "./test/amp",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
		{
			testDir: "./test/agent_otel_merging",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
		{
			testDir:      "./test/assume_role",
			terraformDir: "terraform/ec2/assume_role",
			targets:      map[string]map[string]struct{}{"os": {"al2": {}}},
		},
		{
			testDir: "./test/dualstack_endpoint",
			targets: map[string]map[string]struct{}{"os": {"al2": {}}, "arc": {"amd64": {}}},
		},
	},
	/*
		You can only place 1 mac instance on a dedicate host a single time.
		Therefore, limit down the scope for testing in Mac since EC2 can be done with Linux
		and Mac under the hood share similar plugins with Linux
	*/
	"ec2_mac": {
		{testDir: "../../../test/feature/mac"},
	},
	"ec2_windows_wd": {
		{testDir: "../../../test/workload_discovery"},
	},
	"ec2_windows_wd_nvidia": {
		{testDir: "../../../test/workload_discovery"},
	},
	"ec2_windows": {
		{testDir: "../../../test/feature/windows"},
		{testDir: "../../../test/restart"},
		{testDir: "../../../test/acceptance"},
		{testDir: "../../../test/feature/windows/event_logs"},
		{testDir: "../../../test/feature/windows/eventid_logs"},
		{testDir: "../../../test/feature/windows/event_regex_logs"},
		{testDir: "../../../test/log_state/logfile"},
		{testDir: "../../../test/log_state/windows_event_log"},
		{
			testDir: "../../../test/feature/windows/custom_start/userdata",
			targets: map[string]map[string]struct{}{"os": {"win-2019": {}}},
		},
		{
			testDir: "../../../test/feature/windows/custom_start/ssm_start",
			targets: map[string]map[string]struct{}{"os": {"win-2019": {}}},
		},
		{testDir: "../../../test/ssm_document"},
		{testDir: "../../../test/otel_collect/windows/otlp"},
		{testDir: "../../../test/otel_collect/windows/host_metrics"},
		{testDir: "../../../test/otel_collect/windows/prometheus"},
		// assume role test doesn't add much value, and it already being tested with linux
		//{testDir: "../../../test/assume_role"},
	},
	"ec2_performance": {
		{testDir: "../../test/performance/emf"},
		{testDir: "../../test/performance/logs"},
		{testDir: "../../test/performance/system"},
		{testDir: "../../test/performance/statsd"},
		{testDir: "../../test/performance/collectd"},
		{testDir: "../../test/performance/trace/xray", runMockServer: true},
	},
	"ec2_windows_performance": {
		{testDir: "../../test/performance/windows/logs"},
		{testDir: "../../test/performance/windows/system"},
	},
	"ec2_stress": {
		{testDir: "../../test/stress/emf"},
		{testDir: "../../test/stress/logs"},
		{testDir: "../../test/stress/system"},
		{testDir: "../../test/stress/statsd"},
		{testDir: "../../test/stress/collectd"},
		{testDir: "../../test/stress/prometheus"},
	},
	"ec2_windows_stress": {
		{testDir: "../../test/stress/windows/logs"},
		{testDir: "../../test/stress/windows/system"},
	},
	"ecs_fargate": {
		{testDir: "./test/ecs/service_discovery"},
	},
	"ecs_ec2_daemon": {
		{
			testDir: "./test/metric_value_benchmark",
			targets: map[string]map[string]struct{}{"metadataEnabled": {"enabled": {}}},
		},
		{
			testDir: "./test/statsd",
			targets: map[string]map[string]struct{}{"metadataEnabled": {"enabled": {}}},
		},
		{
			testDir: "./test/emf",
			targets: map[string]map[string]struct{}{"metadataEnabled": {"disabled": {}}},
		},
		{
			testDir: "./test/emf",
			targets: map[string]map[string]struct{}{"metadataEnabled": {"enabled": {}}},
		},
		{
			testDir: "./test/ecs/service_discovery",
			targets: map[string]map[string]struct{}{"metadataEnabled": {"enabled": {}}},
		},
		{
			testDir: "./test/otel_collect/ecs/otlp",
			targets: map[string]map[string]struct{}{"metadataEnabled": {"enabled": {}}},
		},
		{
			testDir: "./test/log_placeholders",
			targets: map[string]map[string]struct{}{"metadataEnabled": {"enabled": {}}},
		},
	},
	"eks_addon": {
		{
			testDir:      "./test/gpu",
			terraformDir: "terraform/eks/addon/gpu",
		},
	},
	"eks_daemon": {
		{
			testDir:      "./test/metric_value_benchmark",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "g4dn.xlarge",
			ami:          "AL2_x86_64_GPU",
		},
		{
			testDir:      "./test/metric_value_benchmark",
			terraformDir: "terraform/eks/daemon/windows/2019",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
		},
		{
			testDir:      "./test/metric_value_benchmark",
			terraformDir: "terraform/eks/daemon/windows/2022",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
		},
		{
			testDir: "./test/statsd", terraformDir: "terraform/eks/daemon/statsd",
			targets: map[string]map[string]struct{}{"arc": {"amd64": {}}},
		},
		{
			testDir: "./test/emf", terraformDir: "terraform/eks/daemon/emf",
			targets: map[string]map[string]struct{}{"arc": {"amd64": {}}},
		},
		{
			testDir: "./test/fluent", terraformDir: "terraform/eks/daemon/fluent/d",
			targets: map[string]map[string]struct{}{"arc": {"amd64": {}}},
		},
		{testDir: "./test/fluent", terraformDir: "terraform/eks/daemon/fluent/bit"},
		{testDir: "./test/fluent", terraformDir: "terraform/eks/daemon/fluent/windows/2022"},
		{
			testDir: "./test/gpu", terraformDir: "terraform/eks/daemon/gpu",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "g4dn.xlarge",
			ami:          "AL2_x86_64_GPU",
		},
		{
			testDir: "./test/gpu_high_frequency_metrics", terraformDir: "terraform/eks/daemon/gpu",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "g4dn.xlarge",
			ami:          "AL2_x86_64_GPU",
		},
		{
			testDir: "./test/awsneuron", terraformDir: "terraform/eks/daemon/awsneuron",
			targets: map[string]map[string]struct{}{"arc": {"amd64": {}}},
			wip:     true,
		},
		{
			testDir: "./test/entity", terraformDir: "terraform/eks/daemon/entity",
			targets: map[string]map[string]struct{}{"arc": {"amd64": {}}},
			wip:     true,
		},
		{
			testDir: "./test/efa", terraformDir: "terraform/eks/daemon/efa",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "c6in.32xlarge",
		},
		{
			testDir: "./test/metric_value_benchmark", terraformDir: "terraform/eks/daemon/credentials/pod_identity",
			targets: map[string]map[string]struct{}{"arc": {"amd64": {}}},
		},
		{
			testDir:      "./test/ebscsi",
			terraformDir: "terraform/eks/daemon/ebs",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
		},
		{
			testDir:      "./test/liscsi",
			terraformDir: "terraform/eks/daemon/liscsi",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "i7i.xlarge",
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/standard",
			terraformDir: "terraform/eks/daemon/otel",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/attr_limit",
			terraformDir: "terraform/eks/daemon/otel-attr-limit",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/filters",
			terraformDir: "terraform/eks/daemon/otel-filters",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/otlp",
			terraformDir: "terraform/eks/daemon/otel-otlp",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/otlp_disabled",
			terraformDir: "terraform/eks/daemon/otel-otlp-disabled",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/cert_manager",
			terraformDir: "terraform/eks/daemon/otel-cert-manager",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
			// wip until it has a few clean runs against chart main.
			wip: true,
		},
		{
			testDir:      "./test/otel/ebs_csi",
			terraformDir: "terraform/eks/daemon/otel-ebs-csi",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/efa",
			terraformDir: "terraform/eks/daemon/otel-efa",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "c5n.9xlarge",
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/gpu",
			terraformDir: "terraform/eks/daemon/otel-gpu",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "g4dn.xlarge",
			ami:          "AL2023_x86_64_NVIDIA",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/gpu_filters",
			terraformDir: "terraform/eks/daemon/otel-gpu-filters",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "g4dn.12xlarge",
			ami:          "AL2023_x86_64_NVIDIA",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/lis_csi",
			terraformDir: "terraform/eks/daemon/otel-lis-csi",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "i7i.xlarge",
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/multi_efa",
			terraformDir: "terraform/eks/daemon/otel-multi-efa",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "c6in.32xlarge",
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/multi_efa_filters",
			terraformDir: "terraform/eks/daemon/otel-multi-efa-filters",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "c6in.32xlarge",
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/multi_efa_dra",
			terraformDir: "terraform/eks/daemon/otel-multi-efa-dra",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "c6in.32xlarge",
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/neuron",
			terraformDir: "terraform/eks/daemon/otel-neuron",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "inf2.xlarge",
			ami:          "AL2023_x86_64_NEURON",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/neuron_filters",
			terraformDir: "terraform/eks/daemon/otel-neuron-filters",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "inf2.xlarge",
			ami:          "AL2023_x86_64_NEURON",
			k8sVersion:   "1.35",
		},
		{
			// Runs ./test/otel/solutions/kserve and knative after vllm, on the same cluster.
			// Needs a chart with the vllm/kserve/knative solutions: CI installs the newest
			// helm-charts release-* branch, and the root fails fast when that branch has
			// none. wip until a release branch includes them.
			testDir:      "./test/otel/solutions/vllm",
			terraformDir: "terraform/eks/daemon/otel-llm-serving",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "m5.2xlarge",
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
			wip:          true,
		},
		{
			testDir:      "./test/otel/neuron_dra",
			terraformDir: "terraform/eks/daemon/otel-neuron-dra",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "trn1.2xlarge",
			ami:          "AL2023_x86_64_NEURON",
			k8sVersion:   "1.35",
		},
		{
			testDir:      "./test/otel/gpu_dra",
			terraformDir: "terraform/eks/daemon/otel-gpu-dra",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "g4dn.12xlarge",
			ami:          "AL2023_x86_64_NVIDIA",
			k8sVersion:   "1.35",
		},
		{
			// Needs a chart with the ray solution: the root fails fast when the
			// helm-charts branch CI installs (helm_chart_branch, default the newest
			// release-*) has none. wip until a release branch includes it.
			testDir:      "./test/otel/solutions/ray",
			terraformDir: "terraform/eks/daemon/otel-ray",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			instanceType: "m5.xlarge",
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
			wip:          true,
		},
		{
			// Java profiling through the chart's java.profiling and otlp.profiles values.
			// CI installs the newest helm-charts release-* branch with the chart's pinned
			// operator, and the root fails fast when that branch has no java.profiling. wip
			// until a chart release carries both and pins an operator with java.profiling;
			// until then the job cannot pass in CI, which sets no operator image: run the
			// root with helm_chart_repo/branch and cwagent_operator_image_repo/tag set to
			// the builds under test.
			testDir:      "./test/otel/java_profiling",
			terraformDir: "terraform/eks/daemon/otel-java-profiling",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
			wip:          true,
		},
		{
			testDir:      "./test/otel/performance",
			terraformDir: "terraform/eks/daemon/otel-performance",
			targets:      map[string]map[string]struct{}{"arc": {"amd64": {}}},
			ami:          "AL2023_x86_64_STANDARD",
			k8sVersion:   "1.35",
			wip:          true,
		},
	},
	"eks_deployment": {
		{testDir: "./test/metric_value_benchmark"},
	},
}

var testTypeToTestConfigE2E = map[string][]testConfig{
	"eks_e2e_jmx": {
		{
			testDir:      "../../../test/e2e/jmx",
			terraformDir: "../../../terraform/e2e/jmx",
		},
	},
	"eks_e2e_containerinsights": {
		{
			testDir: "../../../test/e2e/containerinsights",
		},
	},
}

type partition struct {
	configName string
	tests      []string
	ami        []string
	// testConfigOverrides allows partition-specific test configurations
	// key is testDir, value is the override config
	testConfigOverrides map[string]testConfig
	// excludedTestDirs allows excluding specific test directories from a partition
	excludedTestDirs map[string]struct{}
}

var partitionTests = map[string]partition{
	"commercial": {
		configName: "",
		tests:      []string{},
		ami:        []string{},
	},
	"itar": {
		configName: "_itar",
		tests:      []string{testTypeKeyEc2Linux},
		ami:        []string{"cloudwatch-agent-integration-test-aarch64-al2023*"},
		excludedTestDirs: map[string]struct{}{
			"./test/otel_collect/database_insights":       {},
			"./test/otel_collect/database_insights_plans": {},
			"./test/otel_collect/linux/host_metrics":      {},
			"./test/otel_collect/linux/otlp":              {},
			"./test/otel_collect/linux/profiles":          {},
			"./test/otel_collect/linux/prometheus":        {},
		},
		testConfigOverrides: map[string]testConfig{
			"./test/metric_value_benchmark": {
				// Exclude DiskIOInstanceStore and DiskIOEBS tests - custom AMI doesn't support NVMe instance store metrics
				excludedTests: "diskioinstancestore,diskioebs",
				instanceTypeByArch: map[string]string{
					"amd64": "i3en.large",
					"arm64": "m6g.large", // Use m6g.large since instance store tests are excluded
				},
			},
		},
	},
	"china": {
		configName: "_china",
		tests:      []string{testTypeKeyEc2Linux},
		ami:        []string{"cloudwatch-agent-integration-test-aarch64-al2023*"},
		excludedTestDirs: map[string]struct{}{
			"./test/otel_collect/database_insights":       {},
			"./test/otel_collect/database_insights_plans": {},
			"./test/otel_collect/linux/host_metrics":      {},
			"./test/otel_collect/linux/otlp":              {},
			"./test/otel_collect/linux/profiles":          {},
			"./test/otel_collect/linux/prometheus":        {},
		},
		testConfigOverrides: map[string]testConfig{
			"./test/metric_value_benchmark": {
				// Exclude DiskIOInstanceStore and DiskIOEBS tests - custom AMI doesn't support NVMe instance store metrics
				excludedTests: "diskioinstancestore,diskioebs",
				instanceTypeByArch: map[string]string{
					"amd64": "i3en.large",
					"arm64": "m6g.large", // Use m6g.large since instance store tests are excluded
				},
			},
		},
	},
}

func main() {
	useE2E := flag.Bool("e2e", false, "Use e2e test matrix generation")
	flag.Parse()

	configMap := testTypeToTestConfig
	if *useE2E {
		configMap = testTypeToTestConfigE2E
	}

	for testType, testConfigs := range configMap {
		for _, partition := range partitionTests {
			if len(partition.tests) != 0 && !slices.Contains(partition.tests, testType) {
				continue
			}
			testMatrix := genMatrix(testType, testConfigs, partition.ami, partition.testConfigOverrides, partition.excludedTestDirs)
			writeTestMatrixFile(testType+partition.configName, testMatrix)
		}
	}
}

func generateTestName(testType string, test_directory string) string {
	parts := strings.Split(test_directory, "/")

	// Remove empty parts caused by leading `../`
	var cleaned []string
	for _, part := range parts {
		if part != "" && part != "." && part != ".." {
			cleaned = append(cleaned, part)
		}
	}

	// Reorder: move the first element to the end
	if len(cleaned) > 1 {
		cleaned = append(cleaned[1:], cleaned[0])
	}

	if testType == testTypeKeyEc2SELinux {
		if !strings.HasPrefix(cleaned[0], "selinux") {
			cleaned = append([]string{"selinux"}, cleaned...)
		}
	}

	return strings.Join(cleaned, "_")
}
func genMatrix(testType string, testConfigs []testConfig, ami []string, overrides map[string]testConfig, excludedTestDirs map[string]struct{}) []matrixRow {
	openTestMatrix, err := os.Open(fmt.Sprintf("generator/resources/%v_test_matrix.json", testType))

	if err != nil {
		log.Panicf("can't read file %v_test_matrix.json err %v", testType, err)
	}

	defer openTestMatrix.Close()

	byteValueTestMatrix, _ := io.ReadAll(openTestMatrix)

	var testMatrix []map[string]interface{}
	err = json.Unmarshal(byteValueTestMatrix, &testMatrix)
	if err != nil {
		log.Panicf("can't unmarshall file %v_test_matrix.json err %v", testType, err)
	}

	testMatrixComplete := make([]matrixRow, 0, len(testMatrix))
	for _, test := range testMatrix {
		for _, testConfig := range testConfigs {
			// Skip test dirs excluded for this partition
			if excludedTestDirs != nil {
				if _, excluded := excludedTestDirs[testConfig.testDir]; excluded {
					continue
				}
			}

			// Apply partition-specific overrides if available
			if overrides != nil {
				if override, ok := overrides[testConfig.testDir]; ok {
					if override.excludedTests != "" {
						testConfig.excludedTests = override.excludedTests
					}
					if override.instanceTypeByArch != nil {
						testConfig.instanceTypeByArch = override.instanceTypeByArch
					}
					if override.instanceType != "" {
						testConfig.instanceType = override.instanceType
					}
				}
			}

			//This is to have selinux negative test
			if testConfig.selinuxBranch == "" {
				testConfig.selinuxBranch = "main"
			}

			row := matrixRow{
				TestName:      generateTestName(testType, testConfig.testDir),
				SELinuxBranch: testConfig.selinuxBranch,
				TestDir:       testConfig.testDir,
				TestType:      testType,
				TerraformDir:  testConfig.terraformDir,
				MaxAttempts:   testConfig.maxAttempts,
				ExcludedTests: testConfig.excludedTests,
				WIP:           testConfig.wip,
				TestMode:      testConfig.testMode,
			}
			err = mapstructure.Decode(test, &row)
			if err != nil {
				log.Panicf("can't decode map test %v to metric line struct with error %v", testConfig, err)
			}
			if row.Os != "" {
				row.TestName = row.Os + ":" + row.TestName
			}
			if row.TestType != "" && row.Os == "" {
				row.TestName = row.TestType + ":" + row.TestName
			}
			if testConfig.instanceType != "" {
				row.InstanceType = testConfig.instanceType
			}
			if testConfig.ami != "" {
				row.Ami = testConfig.ami
			}
			if testConfig.k8sVersion != "" {
				row.K8sVersion = testConfig.k8sVersion
			}
			// Apply architecture-specific instance type if configured
			if testConfig.instanceTypeByArch != nil {
				if instanceType, ok := testConfig.instanceTypeByArch[row.Arc]; ok {
					row.InstanceType = instanceType
				}
			}

			if len(ami) != 0 && !slices.Contains(ami, row.Ami) {
				continue
			}

			// Skip if OS is in excluded list
			if testConfig.excludedOs != nil {
				if _, excluded := testConfig.excludedOs[row.Os]; excluded {
					continue
				}
			}

			if testConfig.targets == nil || shouldAddTest(&row, testConfig.targets) {
				testMatrixComplete = append(testMatrixComplete, row)
			}
		}
	}
	return testMatrixComplete
}

// not so robust way to determine a matrix entry should be included to complete test matrix, but it serves the purpose
// struct (matrixRow) field should be added as elif to support more. could use reflection with some tradeoffs
func shouldAddTest(row *matrixRow, targets map[string]map[string]struct{}) bool {
	for key, set := range targets {
		var rowVal string
		if key == "arc" {
			rowVal = row.Arc
		} else if key == "os" {
			rowVal = row.Os
		} else if key == "metadataEnabled" {
			rowVal = row.MetadataEnabled
		}

		if rowVal == "" {
			continue
		}
		_, ok := set[rowVal]
		if !ok {
			return false
		}
	}
	return true
}

func writeTestMatrixFile(testType string, testMatrix []matrixRow) {
	bytes, err := json.MarshalIndent(testMatrix, "", " ")
	if err != nil {
		log.Panicf("Can't marshal json for target os %v, err %v", testType, err)
	}
	err = os.WriteFile(fmt.Sprintf("generator/resources/%v_complete_test_matrix.json", testType), bytes, os.ModePerm)
	if err != nil {
		log.Panicf("Can't write json to file for target os %v, err %v", testType, err)
	}
}
