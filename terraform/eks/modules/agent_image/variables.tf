// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

variable "namespace" {
  type    = string
  default = "amazon-cloudwatch"
}

variable "image" {
  description = "Agent image under test, as repository:tag."
  type        = string
}

variable "use_chart_default_image" {
  description = "Skip the patch and run the chart's default agent image."
  type        = bool
  default     = false
}
