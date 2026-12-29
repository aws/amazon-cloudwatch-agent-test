// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

# us-east-2 for the Transaction Search reason documented in terraform/gcp/gce/variables.tf:
# trace validation reads the aws/spans log group, which only exists where the X-Ray trace
# segment destination is CloudWatchLogs.
variable "region" {
  type    = string
  default = "us-east-2"
}

variable "test_dir" {
  type    = string
  default = "./test/gcp/gke"
  validation {
    condition     = contains(["./test/gcp/gke", "./test/gcp/gke/standard", "./test/gcp/gke/tpu", "./test/gcp/gke/tpu_filters"], var.test_dir)
    error_message = "test_dir must be one of ./test/gcp/gke, ./test/gcp/gke/standard, ./test/gcp/gke/tpu or ./test/gcp/gke/tpu_filters."
  }
}

variable "cwa_github_sha" {
  type    = string
  default = ""
}

# Existing project the cluster is created in (input so CI needs no project create/delete perms).
variable "gcp_project" {
  type    = string
  default = ""
}

# GKE node capacity in us-east1-b has a history of stockouts.
variable "gcp_zone" {
  type    = string
  default = "us-east1-c"
}

# Existing VPC network + subnetwork the cluster attaches to (must exist; no safe default).
variable "gcp_network_name" {
  type    = string
  default = ""
}

variable "gcp_subnetwork_name" {
  type    = string
  default = "default"
}

# Required, not defaulted: the API server is public and this is the only thing scoping it to the runner.
variable "runner_ip" {
  type        = string
  description = "Runner public IP CIDR (e.g. \"1.2.3.4/32\") allowed to reach the GKE API server."
}

# The public IP endpoint of the API server can reset connections from some networks (seen from a laptop).
# The DNS endpoint is reached by name over Google's front end and is authenticated by IAM, not by IP.
variable "use_dns_endpoint" {
  type        = bool
  description = "Reach the API server through the cluster's DNS endpoint instead of its public IP. CI keeps the IP endpoint (false)."
  default     = false
}

variable "gke_node_machine_type" {
  type    = string
  default = "e2-standard-4"
}

variable "gke_node_count" {
  type    = number
  default = 1
}

variable "kubernetes_version" {
  type        = string
  description = "GKE Kubernetes version. null lets GKE pick the default channel's version."
  default     = null
}

variable "cwagent_image_repo" {
  type        = string
  description = "ECR repository URI for the pre-built CWA container image."
}

variable "ecr_region" {
  type        = string
  description = "Region of the integration-test ECR repository (the build publishes to us-west-2 only)."
  default     = "us-west-2"
}

variable "cwagent_image_tag" {
  type        = string
  description = "Image tag (build_id / commit SHA)."
}

variable "helm_chart_repo" {
  type        = string
  description = "Git URL of the helm-charts repository the chart is cloned from. Override it to test a chart change that is only on a fork."
  default     = "https://github.com/aws-observability/helm-charts.git"
}

# Helm 4 (used by the helm provider) never sees the chart's crd-upgrade hook job finish on Kubernetes 1.36, so
# the release stays pending-install and the apply hangs. A fresh install gets its CRDs from the chart's crds/
# directory, so the hooks can be skipped.
variable "helm_disable_hooks" {
  type        = bool
  description = "Skip the chart's hooks when installing it. Set it where the helm release hangs in pending-install."
  default     = false
}

variable "helm_wait" {
  type        = bool
  description = "Wait for the chart's resources to be ready before the helm release counts as created. Set false where the wait never returns (Helm 4 on Kubernetes 1.36)."
  default     = true
}

variable "helm_chart_branch" {
  type    = string
  default = "main"
}

variable "helm_set_values" {
  type        = map(string)
  description = "Additional chart values applied after the suite's own values."
  default     = {}
}

#####################################################################
# TPU suites (test_dir = ./test/gcp/gke/tpu or ./test/gcp/gke/tpu_filters)
#####################################################################
# The defaults are a single-host TPU v5e node with 4 chips (ct5lp-hightpu-4t, 2x2), run by hand on a real GKE
# cluster in us-central1-a. The 1-chip ct5lp-hightpu-1t is charged to a different quota that is 0 in this project.
# Check the machine type, topology and zone against the project's TPU quota before the first run
# (https://cloud.google.com/kubernetes-engine/docs/concepts/tpus).
variable "tpu_machine_type" {
  type        = string
  description = "Machine type of the TPU node pool."
  default     = "ct5lp-hightpu-4t"
}

variable "tpu_accelerator" {
  type        = string
  description = "Value of the cloud.google.com/gke-tpu-accelerator node label for tpu_machine_type; the TPU workloads select on it."
  default     = "tpu-v5-lite-podslice"
}

variable "tpu_topology" {
  type        = string
  description = "Value of the cloud.google.com/gke-tpu-topology node label for tpu_machine_type; the TPU workloads select on it."
  default     = "2x2"
}

variable "tpu_chips_per_pod" {
  type        = number
  description = "google.com/tpu chips each TPU workload pod requests. With the 4-chip default one pod fills one node."
  default     = 4
}

variable "tpu_node_count" {
  type        = number
  description = "TPU nodes to create. null means one per TPU workload namespace plus one idle node."
  default     = null
}

variable "tpu_load_image" {
  type        = string
  description = "Image of the TPU workload. It installs JAX for TPU at start, so it needs outbound internet."
  default     = "python:3.11-slim"
}
