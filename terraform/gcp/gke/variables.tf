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
    condition = contains([
      "./test/gcp/gke",
      "./test/gcp/gke/standard",
      "./test/gcp/gke/filters",
      "./test/gcp/gke/attr_limit",
      "./test/gcp/gke/gpu_filters",
      "./test/gcp/gke/gpu",
      "./test/gcp/gke/gpu_dra",
      "./test/gcp/gke/gpu_managed",
      "./test/gcp/gke/gpu_operator",
    ], var.test_dir)
    error_message = "test_dir must be \"./test/gcp/gke\", \"./test/gcp/gke/standard\", \"./test/gcp/gke/filters\", \"./test/gcp/gke/attr_limit\", \"./test/gcp/gke/gpu_filters\", \"./test/gcp/gke/gpu\", \"./test/gcp/gke/gpu_dra\", \"./test/gcp/gke/gpu_managed\" or \"./test/gcp/gke/gpu_operator\"."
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
  type    = string
  default = "https://github.com/aws-observability/helm-charts.git"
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

# gpu_filters, gpu and gpu_dra: the multi-GPU node pool all three suites share. nvidia-tesla-t4 x2
# fits on an n1-standard-4 (GCP's documented valid vCPU range for 2 T4s is 1-48 vCPUs). 2, not 4: the
# per-device correlation tests only need 1 claimed/correlated GPU plus 1 unclaimed/uncorrelated one to
# meaningfully test per-device logic, and a smaller accelerator count is a smaller, easier-to-satisfy
# capacity request -- confirmed via Cloud Logging that 4xT4 in us-east1-c hit a real GCE_STOCKOUT
# (2026-12-14), not a code problem.
variable "gke_gpu_machine_type" {
  type    = string
  default = "n1-standard-4"
}

variable "gke_gpu_accelerator_type" {
  type    = string
  default = "nvidia-tesla-t4"
}

variable "gke_gpu_accelerator_count" {
  type    = number
  default = 2
}

# gpu_dra only: NVIDIA's GPU DRA driver chart, which replaces the device plugin for that suite.
variable "nvidia_dra_repo" {
  type    = string
  default = "https://helm.ngc.nvidia.com/nvidia"
}

variable "nvidia_dra_chart_version" {
  type        = string
  description = "Empty string lets Helm pick the chart's latest version."
  default     = ""
}

# gpu only: the idle single-GPU node pool, contrasted against the multi-GPU node above.
# nvidia-tesla-t4 x1 fits on an n1-standard-2 (GCP's documented valid vCPU range for 1 T4 is 1-48).
# The Go tests tell nodes apart by the cloud.google.com/gke-nodepool label (gpu-single vs gpu-multi),
# not by machine type, so this value no longer has to differ from gke_gpu_machine_type above for test
# correctness -- it's set smaller here purely because the idle node doesn't need the larger size.
# (Confirmed the hard way this once mattered: this value had regressed to match gke_gpu_machine_type
# while host.type-label-based filtering was still in use, silently merging both node pools' DCGM
# series together and failing every idle-node-specific check -- run 49625381627, 2026-12-15.)
variable "gke_gpu_single_machine_type" {
  type    = string
  default = "n1-standard-2"
}

# gpu_operator only: NVIDIA's GPU Operator chart, which installs the driver (Driver Manager, Ubuntu nodes),
# the container toolkit with CDI and the device plugin on the suite's own node pool. The repo is
# var.nvidia_dra_repo, which is the same NVIDIA chart repository.
variable "gpu_operator_version" {
  type        = string
  description = "Version of NVIDIA's gpu-operator chart for the gpu_operator suite."
  default     = "v26.7.3"
}
