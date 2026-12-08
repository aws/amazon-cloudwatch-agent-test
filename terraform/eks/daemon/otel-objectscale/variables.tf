// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

variable "region" {
  type    = string
  default = "us-west-2"
}

variable "test_dir" {
  type    = string
  default = "./test/otel/objectscale"
}

variable "cwagent_image_repo" {
  type    = string
  default = "public.ecr.aws/cloudwatch-agent/cloudwatch-agent"
}

variable "cwagent_image_tag" {
  type    = string
  default = "latest"
}

variable "use_chart_default_image" {
  description = "Run the chart's default agent image instead of cwagent_image_repo:cwagent_image_tag."
  type        = bool
  default     = false
}

variable "helm_chart_branch" {
  type    = string
  default = "main"
}

variable "k8s_version" {
  type    = string
  default = "1.35"
}

variable "ami_type" {
  type    = string
  default = "AL2023_x86_64_STANDARD"
}

variable "instance_type" {
  description = "Instance type of the measured, agents and tools nodes."
  type        = string
  default     = "m6i.large"
}

variable "kwok_version" {
  description = "kwok release (https://github.com/kubernetes-sigs/kwok/releases) whose controller and stage-fast configuration are installed."
  type        = string
  default     = "v0.8.0"
}

variable "kwok_nodes" {
  description = "Fake nodes to create after the chart install."
  type        = number
  default     = 5
}
