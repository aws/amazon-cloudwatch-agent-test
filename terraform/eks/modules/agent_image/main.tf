// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

# Sets the agent image on every Linux AmazonCloudWatchAgent custom resource
# the chart created in the namespace, so every agent the chart renders (the
# node agent, the cluster scraper and any extra entry under `agents`) runs the
# image under test. Windows custom resources are left alone: their pods only
# schedule on Windows nodes and need a Windows image.
#
# With use_chart_default_image the patch is skipped and the chart's default
# image is tested, for example to reproduce a problem on a released image.
# Either way the image of each custom resource is printed, so the job log
# records which image ran.
#
# Callers put the module after the chart install and kubeconfig update, and
# before restarting the agents.

resource "null_resource" "patch" {
  count    = var.use_chart_default_image ? 0 : 1
  triggers = { timestamp = timestamp() }

  provisioner "local-exec" {
    command = <<-EOT
      set -eu
      sleep 30
      crs=""
      for i in $(seq 1 30); do
        crs=$(kubectl -n ${var.namespace} get amazoncloudwatchagents \
          -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.nodeSelector.kubernetes\.io/os}{"\n"}{end}') || crs=""
        [ -n "$crs" ] && break
        sleep 5
      done
      if [ -z "$crs" ]; then
        echo "No AmazonCloudWatchAgent custom resources in namespace ${var.namespace}" >&2
        exit 1
      fi
      printf '%s\n' "$crs" | while IFS="$(printf '\t')" read -r name os; do
        if [ "$os" = "windows" ]; then
          echo "Skipping Windows custom resource $name"
          continue
        fi
        kubectl -n ${var.namespace} patch amazoncloudwatchagent "$name" --type=json \
          -p='[{"op": "add", "path": "/spec/image", "value": "${var.image}"}]'
      done
      sleep 10
    EOT
  }
}

resource "null_resource" "report" {
  depends_on = [null_resource.patch]
  triggers   = { timestamp = timestamp() }

  provisioner "local-exec" {
    command = <<-EOT
      set -eu
      echo "Agent image source: ${var.use_chart_default_image ? "chart default" : "image under test"}"
      kubectl -n ${var.namespace} get amazoncloudwatchagents \
        -o custom-columns='NAME:.metadata.name,IMAGE:.spec.image'
    EOT
  }
}
