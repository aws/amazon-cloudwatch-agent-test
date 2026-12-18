// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

module "common" {
  source = "../../common"
}

data "azurerm_subnet" "selected" {
  name                 = var.azure_subnet_name
  virtual_network_name = var.azure_vnet_name
  resource_group_name  = var.azure_resource_group
}

#####################################################################
# AKS cluster with OIDC issuer (for AWS cross-cloud web-identity)
#####################################################################
resource "azurerm_kubernetes_cluster" "cwagent" {
  name                = "cwa-aks-integ-${module.common.testing_id}"
  location            = var.azure_location
  resource_group_name = var.azure_resource_group
  dns_prefix          = "cwa-aks-${module.common.testing_id}"
  kubernetes_version  = var.kubernetes_version

  oidc_issuer_enabled       = true
  workload_identity_enabled = true

  # Terraform drives the cluster over the public API server, so restrict it to the runner that created it.
  api_server_access_profile {
    authorized_ip_ranges = [var.runner_ip]
  }

  identity {
    type = "SystemAssigned"
  }

  default_node_pool {
    name                        = "default"
    node_count                  = local.is_filters ? 2 : local.is_attr_limit ? 3 : var.aks_node_count
    vm_size                     = var.aks_node_vm_size
    os_disk_size_gb             = 50
    temporary_name_for_rotation = "tmpdefault"
    vnet_subnet_id              = data.azurerm_subnet.selected.id

    # The standard suite pins its test workloads to this label, as the EKS stack does with its node group
    # (the EKS value is "blue"), and the tests read it back as a custom node label.
    node_labels = merge(
      local.is_standard ? { "ci-test.example.com/node-color" = "blue" } : {},
      local.is_filters ? local.filters_node_labels : {},
    )
  }

  network_profile {
    network_plugin = "azure"
  }
}

#####################################################################
# AWS IAM: trust AKS OIDC issuer for cross-cloud federation
#####################################################################
data "tls_certificate" "aks_oidc" {
  url = azurerm_kubernetes_cluster.cwagent.oidc_issuer_url
}

resource "aws_iam_openid_connect_provider" "aks" {
  url             = azurerm_kubernetes_cluster.cwagent.oidc_issuer_url
  client_id_list  = ["sts.amazonaws.com"]
  thumbprint_list = [data.tls_certificate.aks_oidc.certificates[0].sha1_fingerprint]
}

locals {
  aks_oidc_issuer_host = replace(azurerm_kubernetes_cluster.cwagent.oidc_issuer_url, "https://", "")
  namespace            = "amazon-cloudwatch"
  service_account_name = "cloudwatch-agent"
  cwagent_role_name    = "cwa-aks-integ-role-${module.common.testing_id}"
  kubectl              = "kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n ${local.namespace}"

  # ---- Which test suite this run is for ------------------------------------------------------
  # The same stack serves every AKS suite. var.test_dir selects the suite, and the flags below switch
  # the optional resources on or off with `count`.
  #   test_dir = ./test/azure/aks                   OTLP: default:otel agent plus a load generator
  #   test_dir = ./test/azure/aks/containerinsights OTel Container Insights (plus KEDA and Karpenter)
  #   test_dir = ./test/azure/aks/standard          OTel Container Insights checked in depth, with test workloads
  #   test_dir = ./test/azure/aks/filters           the chart's otelFilters (namespaces, labels, metric names) on 2 nodes
  #   test_dir = ./test/azure/aks/attr_limit        the attribute-limit processor on 3 nodes with many labels
  #   test_dir = ./test/azure/aks/gpu               NVIDIA GPU metrics on an AKS-managed GPU pool
  #   test_dir = ./test/azure/aks/gpudriver         NVIDIA GPU metrics on driver-install GPU pools
  #   test_dir = ./test/azure/aks/gpubyo            NVIDIA GPU metrics on a bring-your-own-driver GPU pool
  is_ci         = var.test_dir == "./test/azure/aks/containerinsights"
  is_standard   = var.test_dir == "./test/azure/aks/standard"
  is_filters    = var.test_dir == "./test/azure/aks/filters"
  is_attr_limit = var.test_dir == "./test/azure/aks/attr_limit"
  is_gpu        = var.test_dir == "./test/azure/aks/gpu"
  is_gpu_driver = var.test_dir == "./test/azure/aks/gpudriver"
  is_gpu_byo    = var.test_dir == "./test/azure/aks/gpubyo"
  # Suites with GPU node pools.
  has_gpu = local.is_gpu || local.is_gpu_driver || local.is_gpu_byo
  # Suites that run OTel Container Insights, and so the cluster-scraper as well as the node agent.
  otel_ci = local.is_ci || local.is_standard || local.is_filters || local.is_attr_limit || local.has_gpu

  # ---- filters suite ---------------------------------------------------------------------------
  # Copies terraform/eks/daemon/otel-filters. Node labels the nodeLabels filter keeps or removes (the two
  # karpenter.k8s.aws labels are fixtures: the cluster runs no Karpenter), the test namespaces (the first two
  # are kept by the namespaces filter; filters-exact-other starts with the exact include entry
  # filters-exact, so it is kept only if the exact entry wrongly matches as a prefix) and the stand-in
  # inference servers' namespaces (one kept, one dropped).
  filters_node_labels = {
    "filters-e2e-node-keep"                = "v"
    "filters-e2e-node-drop"                = "v"
    "filters-e2e.example.com/drop-a"       = "v"
    "filters-e2e.example.com/drop-b"       = "v"
    "karpenter.k8s.aws/instance-gpu-name"  = "t4"
    "karpenter.k8s.aws/instance-gpu-count" = "1"
  }
  filters_namespaces           = ["filters-keep-a", "filters-exact", "filters-keep-secret-b", "filters-exact-other"]
  filters_inference_namespaces = ["filters-keep-a", "filters-keep-secret-b"]
  filters_sender_script        = "${path.module}/../../otlp_service_sender.sh"
  # otelFilters values are lists, so they go in as YAML instead of as --set strings.
  filters_values_yaml = <<-EOT
    otelContainerInsights:
      solutions:
        vllm:
          enabled: true
        knative:
          dataPlane:
            enabled: true
    otelFilters:
      namespaces:
        include: ["filters-keep-*", "filters-exact"]
        exclude: ["filters-keep-secret*"]
      metricNames:
        include: ["container_*", "kube_pod_info", "k8s.pod.*", "node_load1", "vllm:num_requests_running", "revision_request_count", "otlp_e2e_requests"]
        exclude: ["container_network_*", "container_memory_usage_bytes"]
      podLabels:
        include: ["app", "filters-e2e-keep*", "filters-e2e.example.com/keep*", "pod-template-hash"]
        exclude: ["filters-e2e-keep-secret"]
      nodeLabels:
        include: ["*", "karpenter.k8s.aws/instance-gpu-name"]
        exclude: ["filters-e2e-node-drop", "filters-e2e.example.com/*"]
  EOT

  # ---- attr_limit suite ------------------------------------------------------------------------
  # Copies terraform/eks/daemon/otel-attr-limit. The 3 nodes of the default pool get labels with kubectl
  # (not node pool labels, so the label count does not depend on pool limits): sentinel labels that mark each
  # drop tier, and padding labels that push the attribute count past the processor's limit of 150. low and mid
  # carry 130+ node labels, high carries 40 and a pod with 138 labels, so the processor drops tiers on each.
  # The eks.amazonaws.com labels are fixtures: EKS sets them on its own nodes.
  al_tier1   = { "helm.sh/chart" = "test-chart", "release" = "test-release" }
  al_tier2   = { "pod-template-generation" = "1" }
  al_tier3   = { "karpenter.sh/sentinel-known" = "v", "nvidia.com/sentinel-known" = "v" }
  al_tier4   = { "eks.amazonaws.com/capacityType" = "ON_DEMAND", "eks.amazonaws.com/nodegroup" = "attr-limit" }
  al_tier6   = { "ci-test.example.com/sentinel-customer-a" = "v", "ci-test.example.com/sentinel-customer-b" = "v" }
  al_pad_20  = { for i in range(1, 21) : "ci-test.example.com/pad-${format("%03d", i)}" => "v" }
  al_pad_108 = { for i in range(1, 109) : "ci-test.example.com/pad-${format("%03d", i)}" => "v" }
  al_pad_120 = { for i in range(1, 121) : "ci-test.example.com/pad-${format("%03d", i)}" => "v" }
  al_common  = merge(local.al_tier1, local.al_tier2, local.al_tier3, local.al_tier4, local.al_tier6)
  al_labels = {
    low  = merge(local.al_common, local.al_pad_108, { "ci-test.example.com/node-color" = "white", "ci-test.example.com/attr-limit-node" = "node-low" })
    mid  = merge(local.al_common, local.al_pad_120, { "ci-test.example.com/node-color" = "white", "ci-test.example.com/attr-limit-node" = "node-mid" })
    high = merge(local.al_common, local.al_pad_20, { "ci-test.example.com/node-color" = "white", "ci-test.example.com/attr-limit-node" = "node-high" })
  }
  # 135 padding pod labels + 3 explicit = 138 pod labels on the high deployment. aaa-sentinel-pod sorts before
  # the padding labels so it is dropped first when the processor prunes the last tier.
  # Each line carries its own indent (8 spaces, the depth of the other pod labels in the manifest below).
  al_extra_pod_labels_yaml = {
    low = ""
    mid = ""
    high = join("\n", concat(
      ["        app.kubernetes.io/part-of: attr-limit-test", "        ci-test.example.com/aaa-sentinel-pod: v"],
      [for i in range(1, 136) : "        ci-test.example.com/pod-pad-${format("%03d", i)}: v"],
    ))
  }

  # Must match serviceName in test/azure/aks/aks_test.go -- the test derives the expected log stream
  # and the trace query filter from it.
  load_gen_service_name     = "aks-otlp-test-service"
  load_gen_duration_seconds = 180

  # ---- GPU node pools -------------------------------------------------------------------------
  # GPU suites add node pools next to the default system pool, one node per pool. The pool names are
  # not free-form: the Go tests find each pool's nodes by the name (kubernetes.azure.com/agentpool),
  # so they must match test/azure/aks/gpu and test/azure/aks/gpudriver.
  #
  # "managed" is AKS's --enable-managed-gpu flag. In the core CLI it takes no value: a managed pool passes
  # the flag, and a pool without it gets only the driver (--gpu-driver defaults to Install):
  #   managed = true   AKS installs the NVIDIA driver, the device plugin and a host DCGM exporter
  #                    (metrics on :19400). The chart's own dcgm-exporter pod (:9400) runs on the node too
  #                    and reports everything except profiling; the chart scrapes the host exporter
  #                    (job "dcgm-host") for the DCGM_FI_PROF_* fields only (dcgmExporter.profiling=auto).
  #   managed = false  AKS installs only the driver. The device plugin is installed by this stack. The
  #                    chart's dcgm-exporter pod (:9400) is the only source and, with
  #                    dcgmExporter.profiling=enabled, reports the profiling fields too.
  #
  #   byo = true       (with managed = false) the pool is created with --gpu-driver None: AKS installs
  #                    nothing, and the NVIDIA GPU Operator (helm_release.gpu_operator) provides the
  #                    driver, toolkit and device plugin. Until it does, the chart's exporter cannot start.
  #
  # "labels" is a space-separated list of key=value node labels. node-color=green is what the tests
  # filter on; nvidia.com/gpu.present=true is what the device plugin and the toolkit marker target.
  #
  # Per suite:
  #   gpu       gpumanaged: AKS installs driver, device plugin and a host DCGM exporter (:19400); the chart's
  #             exporter pod (:9400) runs next to it and the chart scrapes the host exporter for profiling.
  #   gpubyo    gpubyo: no driver from AKS; the GPU Operator installs it after the chart, and the chart's
  #             dcgm-exporter pod (:9400) recovers by itself. gpubyo runs multi-gpu-burn.
  #   gpudriver gpuidle, gpuburn: AKS installs the driver only; the test installs the device plugin and the
  #             chart's dcgm-exporter pod (:9400) runs on both. gpuidle stays idle, gpuburn runs multi-gpu-burn
  #             (the EKS gpu_single and gpu_multi node groups).
  gpu_pools = local.is_gpu ? {
    gpumanaged = { managed = true, byo = false, size = var.aks_gpu_vm_size, labels = "ci-test.example.com/node-color=green" }
    } : local.is_gpu_driver ? {
    gpuidle = { managed = false, byo = false, size = var.aks_gpu_vm_size, labels = "ci-test.example.com/node-color=green nvidia.com/gpu.present=true" }
    gpuburn = { managed = false, byo = false, size = var.aks_gpu_burn_vm_size, labels = "ci-test.example.com/node-color=green nvidia.com/gpu.present=true" }
    } : local.is_gpu_byo ? {
    # No nvidia.com/gpu.present label: the GPU Operator's node feature discovery sets it once the node is ready.
    gpubyo = { managed = false, byo = true, size = var.aks_gpu_vm_size, labels = "ci-test.example.com/node-color=green" }
  } : {}
  # Pool that runs the multi-gpu-burn load (the busy GPU). In the gpudriver suite the other pool,
  # gpuidle, deliberately runs nothing so the tests can check idle-GPU readings.
  gpu_burn_pool = local.is_gpu ? "gpumanaged" : local.is_gpu_byo ? "gpubyo" : "gpuburn"
  # Keeps ordinary pods off the (expensive) GPU nodes. The chart's agents tolerate every taint, and
  # the GPU workloads in this file tolerate this one explicitly.
  gpu_taint = "sku=gpu:NoSchedule"

  # The Helm chart to install. By default the stack clones var.helm_chart_repo at
  # var.helm_chart_branch. Set var.helm_chart_path to install a local checkout instead, for example
  # a chart branch that is not merged upstream yet.
  chart_dir = var.helm_chart_path != "" ? var.helm_chart_path : "./helm-charts/charts/amazon-cloudwatch-observability"

  # Chart values that differ per suite, keyed by test_dir. They are merged over the common values in
  # helm_values below. Both GPU suites turn classic Container Insights off and OTel Container
  # Insights plus the chart's DCGM exporter on.
  suite_helm_values = {
    "./test/azure/aks" = {
      "otelContainerInsights.enabled" = "false"
      "agent.config"                  = "default:otel"
    }
    "./test/azure/aks/containerinsights" = {
      "otelContainerInsights.enabled"      = "true"
      "otelContainerInsights.logs.enabled" = "true"
    }
    # Same chart values as containerinsights. Keda and Karpenter stay stubs-only (not deployed here yet).
    "./test/azure/aks/standard" = {
      "otelContainerInsights.enabled"      = "true"
      "otelContainerInsights.logs.enabled" = "true"
    }
    # The otelFilters lists are in local.filters_values_yaml (helm_release.values).
    "./test/azure/aks/filters" = {
      "otelContainerInsights.enabled"      = "true"
      "otelContainerInsights.logs.enabled" = "true"
    }
    # Same chart values as the EKS otel-attr-limit stack: OTel Container Insights on, nothing else.
    "./test/azure/aks/attr_limit" = {
      "otelContainerInsights.enabled" = "true"
    }
    "./test/azure/aks/gpu" = {
      "containerInsights.enabled"     = "false"
      "otelContainerInsights.enabled" = "true"
      "dcgmExporter.enabled"          = "true"
      # "auto" is the chart default on AKS: the chart's exporter leaves the profiling fields out, because
      # AKS's host exporter holds the GPU's profiling counters, and the agent scrapes that exporter for them.
      "dcgmExporter.profiling" = "auto"
      # TEMPORARY, same pin as gpudriver (see there): the chart's exporter now runs on this pool too.
      "dcgmExporter.image.tag" = "4.6.1-4.8.4-distroless"
    }
    "./test/azure/aks/gpudriver" = {
      "containerInsights.enabled"     = "false"
      "otelContainerInsights.enabled" = "true"
      "dcgmExporter.enabled"          = "true"
      # Nothing else on these nodes runs DCGM, so the exporter can hold the profiling counters and serve
      # the DCGM_FI_PROF_* fields itself. On AKS the chart default (auto) leaves them out.
      "dcgmExporter.profiling" = "enabled"
      # TEMPORARY: pin the chart's exporter image. The chart on upstream main defaults to 4.7.0-4.9.0-distroless,
      # whose pods crash at start with "read config file /etc/dcgm-exporter/config.yaml: no such file" (run
      # 44269601040, operator 3.8.1). Remove this once the chart and operator agree on the exporter.
      "dcgmExporter.image.tag" = "4.6.1-4.8.4-distroless"
    }
    # Same as gpudriver: nothing but the chart's exporter runs DCGM on the node, so it serves the profiling
    # fields itself. The annotation the NRI plugin needs is in local.byo_values_yaml (helm_release.values).
    "./test/azure/aks/gpubyo" = {
      "containerInsights.enabled"     = "false"
      "otelContainerInsights.enabled" = "true"
      "dcgmExporter.enabled"          = "true"
      "dcgmExporter.profiling"        = "enabled"
      # TEMPORARY, same pin as gpudriver (see there).
      "dcgmExporter.image.tag" = "4.6.1-4.8.4-distroless"
    }
  }

  # Chart values of the gpubyo suite that are not plain key=value pairs. The annotation makes the NRI plugin of the
  # GPU Operator inject the driver libraries into the exporter pod; without it the pod keeps failing even after
  # the driver is installed. The chart copies it from the DcgmExporter resource onto the pod.
  byo_values_yaml = <<-EOT
    dcgmExporter:
      podAnnotations:
        nvidia.cdi.k8s.io/container.dcgm-exporter: "management.nvidia.com/gpu=all"
  EOT

  # NVIDIA GPU Operator values for the gpubyo suite (verified on a Tesla T4, Ubuntu 24.04).
  #  - dcgm and dcgmExporter off: a second exporter on the same GPU would compete with the chart's.
  #  - cdi + nriPluginEnabled: the toolkit injects the driver into pods that ask for it by annotation, and
  #    NRI_MANAGEMENT_CDI_DEVICE_NAMESPACES allows that for the agent's namespace.
  #  - tolerations: only because the pool is tainted ${local.gpu_taint}. Setting them REPLACES the chart's
  #    defaults, so the defaults are repeated.
  gpu_operator_values_yaml = <<-EOT
    dcgmExporter:
      enabled: false
    dcgm:
      enabled: false
    cdi:
      enabled: true
      nriPluginEnabled: true
    toolkit:
      env:
        - name: NRI_MANAGEMENT_CDI_DEVICE_NAMESPACES
          value: ${local.namespace}
    daemonsets:
      tolerations:
        - key: nvidia.com/gpu
          operator: Exists
          effect: NoSchedule
        - key: sku
          operator: Equal
          value: gpu
          effect: NoSchedule
    node-feature-discovery:
      worker:
        tolerations:
          - key: node-role.kubernetes.io/control-plane
            operator: Equal
            value: ""
            effect: NoSchedule
          - key: nvidia.com/gpu
            operator: Exists
            effect: NoSchedule
          - key: sku
            operator: Equal
            value: gpu
            effect: NoSchedule
  EOT

  # Final chart values, in increasing priority: common values, then the suite's values, then
  # var.helm_set_values (anything passed on the command line wins).
  helm_values = merge(
    {
      "clusterName"                = azurerm_kubernetes_cluster.cwagent.name
      "region"                     = var.region
      "k8sMode"                    = "AKS"
      "roleArn"                    = aws_iam_role.cwagent.arn
      "applicationSignals.enabled" = "false"
      "containerInsights.enabled"  = "false"
      "containerLogs.enabled"      = "false"
    },
    local.suite_helm_values[var.test_dir],
    var.helm_set_values,
  )
}

data "aws_iam_policy_document" "cwagent_assume_role" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRoleWithWebIdentity"]

    principals {
      type        = "Federated"
      identifiers = [aws_iam_openid_connect_provider.aks.arn]
    }

    condition {
      test     = "StringEquals"
      variable = "${local.aks_oidc_issuer_host}:sub"
      values   = ["system:serviceaccount:${local.namespace}:${local.service_account_name}"]
    }

    condition {
      test     = "StringEquals"
      variable = "${local.aks_oidc_issuer_host}:aud"
      values   = ["sts.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "cwagent" {
  name               = local.cwagent_role_name
  assume_role_policy = data.aws_iam_policy_document.cwagent_assume_role.json
}

resource "aws_iam_role_policy_attachment" "cwagent_server_policy" {
  role       = aws_iam_role.cwagent.name
  policy_arn = "arn:aws:iam::aws:policy/CloudWatchAgentServerPolicy"
}

#####################################################################
# ECR pull secret: AKS nodes cannot pull the integration-test image from
# private ECR on their own, and the chart has no imagePullSecrets value.
#####################################################################
locals {
  cwagent_image_repo = replace(var.cwagent_image_repo, "/\\.ecr\\.[a-z0-9-]+\\./", ".ecr.${var.ecr_region}.")
}

data "aws_ecr_authorization_token" "ecr" {
  provider = aws.ecr
}

resource "kubernetes_namespace" "cwagent" {
  metadata {
    name = local.namespace
  }
}

resource "kubernetes_secret" "ecr_pull" {
  metadata {
    name      = "ecr-pull-secret"
    namespace = kubernetes_namespace.cwagent.metadata[0].name
  }
  type = "kubernetes.io/dockerconfigjson"
  data = {
    ".dockerconfigjson" = jsonencode({
      auths = {
        (split("/", local.cwagent_image_repo)[0]) = {
          auth = data.aws_ecr_authorization_token.ecr.authorization_token
        }
      }
    })
  }
}

#####################################################################
# Kubeconfig for the kubectl steps below
#####################################################################
resource "local_sensitive_file" "kubeconfig" {
  content         = azurerm_kubernetes_cluster.cwagent.kube_config_raw
  filename        = "${path.module}/kubeconfig"
  file_permission = "0600"
}

#####################################################################
# GPU node pools (gpu, gpudriver). The azurerm provider cannot create managed
# GPU node pools, so the pools are added with the az CLI, one after the
# other (AKS rejects concurrent operations on a cluster).
# Deleting the cluster removes them, so there is no separate destroy step.
#
# Requirements on the machine running terraform:
#   - the Azure CLI (az) 2.85.0 or later, logged in, or with ARM_CLIENT_ID, ARM_CLIENT_SECRET
#     and ARM_TENANT_ID in the environment (the command then logs in with that service principal)
#   - quota for the GPU VM size in the region
# Managed GPU is part of the core CLI, so no aks-preview extension is used: the command points
# AZURE_EXTENSION_DIR at an empty temporary directory, so extensions installed on a shared runner
# are not loaded and the run shows that the core CLI is enough.
#####################################################################
resource "null_resource" "gpu_node_pool" {
  count = local.has_gpu ? 1 : 0

  triggers = { cluster_id = azurerm_kubernetes_cluster.cwagent.id }

  provisioner "local-exec" {
    command     = <<-EOT
      set -euo pipefail
      # A temporary directory, removed when the command exits, holds the extension directory (left
      # empty, so only the core CLI is used) and, below, the login.
      work="$(mktemp -d)"
      trap 'rm -rf "$work"' EXIT
      export AZURE_EXTENSION_DIR="$work/extensions"
      # The azurerm provider reads the ARM_* variables itself, but the az CLI does not: on a CI
      # runner nobody has run "az login". When a service principal is in the environment, log in
      # with it. A temporary config directory keeps the login off the (shared) runner.
      if [ -n "$${ARM_CLIENT_ID:-}" ]; then
        export AZURE_CONFIG_DIR="$work/config"
        az login --service-principal --username "$ARM_CLIENT_ID" --password "$ARM_CLIENT_SECRET" \
          --tenant "$ARM_TENANT_ID" --only-show-errors --output none
      fi
      # One az call per pool in local.gpu_pools, rendered by the template loop below. The
      # $${ARM_SUBSCRIPTION_ID:+...} part is bash, not Terraform: it adds --subscription only when
      # that variable is set.
      %{~for name, pool in local.gpu_pools~}
      az aks nodepool add $${ARM_SUBSCRIPTION_ID:+--subscription "$ARM_SUBSCRIPTION_ID"} \
        --resource-group '${var.azure_resource_group}' \
        --cluster-name '${azurerm_kubernetes_cluster.cwagent.name}' \
        --name ${name} \
        --node-count 1 \
        --node-vm-size '${pool.size}' \
        --vnet-subnet-id '${data.azurerm_subnet.selected.id}' \
        --node-taints '${local.gpu_taint}' \
        --labels ${pool.labels} ${pool.managed ? "--enable-managed-gpu" : ""} ${pool.byo ? "--gpu-driver None" : ""} \
        --only-show-errors --output none
      %{~endfor~}
    EOT
    interpreter = ["/bin/bash", "-c"]
  }
}

# Driver-install pools (gpudriver) get no device plugin from AKS, so nothing would advertise the
# nvidia.com/gpu resource that the gpu-burn pod requests. Install NVIDIA's plugin chart. Its default
# node affinity matches the nvidia.com/gpu.present label set on these pools, as on the EKS GPU node
# groups. The tolerations let it run on the tainted GPU nodes. Managed-GPU pools do not need this,
# because AKS runs its own plugin there.
resource "helm_release" "nvidia_device_plugin" {
  count      = local.is_gpu_driver ? 1 : 0
  name       = "nvidia-device-plugin"
  repository = "https://nvidia.github.io/k8s-device-plugin"
  chart      = "nvidia-device-plugin"
  namespace  = "kube-system"

  set = [
    { name = "tolerations[0].key", value = "sku" },
    { name = "tolerations[0].operator", value = "Exists" },
    { name = "tolerations[0].effect", value = "NoSchedule" },
    { name = "tolerations[1].key", value = "nvidia.com/gpu" },
    { name = "tolerations[1].operator", value = "Exists" },
    { name = "tolerations[1].effect", value = "NoSchedule" },
  ]

  depends_on = [null_resource.gpu_node_pool]
}

# Same toolkit-ready marker as terraform/eks/daemon/otel-gpu, on the driver-install GPU nodes.
# NVIDIA components can gate on the node file /run/nvidia/validations/toolkit-ready, which the NVIDIA
# GPU Operator normally creates. This stack has no GPU Operator, so a privileged init container
# creates the file once per node and a pause container keeps the pod alive. Bidirectional mount
# propagation makes the file visible to other pods on the node. This copies the EKS stack
# (terraform/eks/daemon/otel-gpu); the file is a no-op for components that do not look for it.
resource "kubernetes_daemon_set_v1" "nvidia_toolkit_ready" {
  count = local.is_gpu_driver ? 1 : 0
  metadata {
    name      = "nvidia-toolkit-ready"
    namespace = "kube-system"
  }
  spec {
    selector {
      match_labels = { app = "nvidia-toolkit-ready" }
    }
    template {
      metadata {
        labels = { app = "nvidia-toolkit-ready" }
      }
      spec {
        node_selector = { "nvidia.com/gpu.present" = "true" }
        toleration {
          key      = "sku"
          operator = "Exists"
          effect   = "NoSchedule"
        }
        toleration {
          key      = "nvidia.com/gpu"
          operator = "Exists"
          effect   = "NoSchedule"
        }
        init_container {
          name    = "create-marker"
          image   = "busybox:1.36"
          command = ["sh", "-c", "mkdir -p /run/nvidia/validations && touch /run/nvidia/validations/toolkit-ready"]
          security_context {
            privileged = true
          }
          volume_mount {
            name              = "run-nvidia"
            mount_path        = "/run/nvidia"
            mount_propagation = "Bidirectional"
          }
        }
        container {
          name  = "pause"
          image = "registry.k8s.io/pause:3.9"
        }
        volume {
          name = "run-nvidia"
          host_path {
            path = "/run/nvidia"
          }
        }
      }
    }
  }
  depends_on = [null_resource.gpu_node_pool]
}

#####################################################################
# Bring-your-own-driver pool (gpubyo). The pool has no driver (--gpu-driver None), so the order matters,
# and it is the point of the suite: the chart goes in first, its exporter pod fails for want of
# libnvidia-ml, and then the NVIDIA GPU Operator provides the driver and the pod must start by itself.
#   1. byo_baseline  waits for the exporter pod to fail with ERROR_LIBRARY_NOT_FOUND and records what it
#                    saw in the ConfigMap byo-baseline (the Go tests read it back). It never fails the
#                    apply: if the failure is not seen, the Go test reports it.
#   2. gpu_operator  installs the driver, toolkit (with the NRI plugin) and device plugin.
#   3. byo_recovery  waits for the SAME exporter pod to become Ready with no manual step, and for the node to
#                    advertise nvidia.com/gpu. It fails the apply if that does not happen, because
#                    nothing after it can work.
#####################################################################
resource "null_resource" "byo_baseline" {
  count = local.is_gpu_byo ? 1 : 0
  provisioner "local-exec" {
    command = <<-EOT
      set -u
      name=""; restarts=0; ready=""; line=""
      for i in $(seq 1 30); do
        pod=$(${local.kubectl} get pod -l app.kubernetes.io/name=dcgm-exporter -o name | head -n 1)
        if [ -n "$pod" ]; then
          name=$${pod#pod/}
          restarts=$(${local.kubectl} get pod "$name" -o jsonpath='{.status.containerStatuses[0].restartCount}' 2>/dev/null)
          restarts=$${restarts:-0}
          line=$( (${local.kubectl} logs "$name" --tail=-1 2>/dev/null; ${local.kubectl} logs "$name" --previous --tail=-1 2>/dev/null) | grep -m 1 ERROR_LIBRARY_NOT_FOUND || true)
          if [ -n "$line" ] && [ "$restarts" -ge 1 ]; then break; fi
        fi
        sleep 10
      done
      ready=$(${local.kubectl} get pod "$name" -o jsonpath='{.status.containerStatuses[0].ready}' 2>/dev/null || true)
      echo "=== pre-driver baseline: pod=$name restarts=$restarts ready=$ready"
      echo "log line: $line"
      ${local.kubectl} get pods -o wide || true
      ${local.kubectl} delete configmap byo-baseline --ignore-not-found
      ${local.kubectl} create configmap byo-baseline \
        --from-literal=pod-name="$name" --from-literal=restart-count="$restarts" \
        --from-literal=ready="$${ready:-false}" --from-literal=log-line="$line"
    EOT
  }
  depends_on = [helm_release.aws_observability, null_resource.gpu_node_pool]
}

resource "helm_release" "gpu_operator" {
  count            = local.is_gpu_byo ? 1 : 0
  name             = "gpu-operator"
  repository       = "https://helm.ngc.nvidia.com/nvidia"
  chart            = "gpu-operator"
  version          = var.gpu_operator_version
  namespace        = "gpu-operator"
  create_namespace = true
  values           = [local.gpu_operator_values_yaml]
  # Readiness is checked in byo_recovery, which also records how long it took.
  wait    = false
  timeout = 900

  depends_on = [null_resource.byo_baseline]
}

resource "null_resource" "byo_recovery" {
  count = local.is_gpu_byo ? 1 : 0
  provisioner "local-exec" {
    command = <<-EOT
      set -u
      kc() { kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' "$@"; }
      before=$(${local.kubectl} get configmap byo-baseline -o jsonpath='{.data.pod-name}')
      start=$(date +%s)
      recovery_failed() {
        echo "BYO recovery failed: $1"
        kc get pods -A -o wide || true
        kc -n gpu-operator describe pods || true
        ${local.kubectl} describe pod -l app.kubernetes.io/name=dcgm-exporter || true
        ${local.kubectl} logs -l app.kubernetes.io/name=dcgm-exporter --tail=50 || true
        exit 1
      }
      [ -n "$before" ] || recovery_failed "the baseline step found no exporter pod"
      ok=""
      for i in $(seq 1 90); do
        ready=$(${local.kubectl} get pod "$before" -o jsonpath='{.status.containerStatuses[0].ready}' 2>/dev/null || true)
        if [ "$ready" = "true" ]; then ok=yes; break; fi
        sleep 10
      done
      [ -n "$ok" ] || recovery_failed "exporter pod $before is not Ready 15 minutes after the GPU Operator was installed"
      seconds=$(( $(date +%s) - start ))
      gpus=""
      for i in $(seq 1 30); do
        gpus=$(kc get nodes -l kubernetes.azure.com/agentpool=gpubyo -o jsonpath='{.items[0].status.allocatable.nvidia\.com/gpu}' 2>/dev/null || true)
        if [ "$gpus" = "1" ]; then break; fi
        sleep 10
      done
      [ "$gpus" = "1" ] || recovery_failed "the node does not advertise nvidia.com/gpu"
      echo "=== recovered: exporter pod $before Ready $seconds s after the GPU Operator install"
      ${local.kubectl} delete configmap byo-recovery --ignore-not-found
      ${local.kubectl} create configmap byo-recovery --from-literal=pod-name="$before" --from-literal=seconds="$seconds"
    EOT
  }
  depends_on = [helm_release.gpu_operator]
}

#####################################################################
# Helm chart install
#####################################################################
data "external" "clone_helm_chart" {
  count = var.helm_chart_path == "" ? 1 : 0
  program = ["bash", "-c", <<-EOT
    rm -rf ./helm-charts
    git clone -b ${var.helm_chart_branch} ${var.helm_chart_repo} ./helm-charts
    %{~if local.is_ci || local.is_filters~}
    # The OTLP checks of the containerinsights and filters suites need the chart's OTLP endpoint. A chart without it
    # would install fine and fail them later, so stop here with the reason.
    if ! grep -qE '^otlp:' ./helm-charts/charts/amazon-cloudwatch-observability/values.yaml; then
      echo '${var.helm_chart_repo}@${var.helm_chart_branch} has no top-level otlp block in values.yaml' >&2
      exit 1
    fi
    %{~endif~}
    echo '{"status":"ready"}'
  EOT
  ]
}

resource "helm_release" "aws_observability" {
  name      = "amazon-cloudwatch-observability"
  chart     = local.chart_dir
  namespace = kubernetes_namespace.cwagent.metadata[0].name

  set    = [for name, value in local.helm_values : { name = name, value = value }]
  values = local.is_filters ? [local.filters_values_yaml] : local.is_gpu_byo ? [local.byo_values_yaml] : []

  depends_on = [
    data.external.clone_helm_chart,
    aws_iam_role_policy_attachment.cwagent_server_policy,
    null_resource.gpu_node_pool,
    helm_release.nvidia_device_plugin,
    kubernetes_daemon_set_v1.nvidia_toolkit_ready,
    null_resource.ci_otlp_log_group_cleanup,
    null_resource.attr_limit_node_labels,
  ]
}

#####################################################################
# Point the chart's agents at the image under test
#####################################################################
resource "null_resource" "update_image" {
  depends_on = [helm_release.aws_observability, kubernetes_secret.ecr_pull]
  triggers   = { timestamp = timestamp() }
  provisioner "local-exec" {
    command = <<-EOT
      sleep 30
      ${local.kubectl} patch serviceaccount ${local.service_account_name} \
        -p '{"imagePullSecrets":[{"name":"${kubernetes_secret.ecr_pull.metadata[0].name}"}]}'
      ${local.kubectl} patch AmazonCloudWatchAgent cloudwatch-agent --type='json' \
        -p='[{"op": "replace", "path": "/spec/image", "value": "${local.cwagent_image_repo}:${var.cwagent_image_tag}"}]'
      %{~if local.otel_ci~}
      ${local.kubectl} patch AmazonCloudWatchAgent cloudwatch-agent-cluster-scraper --type='json' \
        -p='[{"op": "replace", "path": "/spec/image", "value": "${local.cwagent_image_repo}:${var.cwagent_image_tag}"}]'
      %{~endif~}
      sleep 10
    EOT
  }
}

resource "null_resource" "restart_pods" {
  depends_on = [null_resource.update_image]
  triggers   = { timestamp = timestamp() }
  provisioner "local-exec" {
    command = <<-EOT
      ${local.kubectl} rollout restart daemonset/cloudwatch-agent
      ${local.kubectl} rollout status daemonset/cloudwatch-agent --timeout=300s
      %{~if local.otel_ci~}
      ${local.kubectl} rollout restart deployment/cloudwatch-agent-cluster-scraper
      ${local.kubectl} rollout status deployment/cloudwatch-agent-cluster-scraper --timeout=300s
      %{~endif~}
    EOT
  }
}

#####################################################################
# Load generator (otlp): pushes OTLP to the agent's host port for 3 min
#####################################################################
resource "kubernetes_job_v1" "otlp_load" {
  count = local.is_ci || local.is_standard || local.is_filters || local.is_attr_limit ? 0 : 1
  metadata {
    name      = "otlp-load-generator"
    namespace = kubernetes_namespace.cwagent.metadata[0].name
  }

  spec {
    backoff_limit = 0

    template {
      metadata {
        labels = { app = "otlp-load" }
      }

      spec {
        host_network   = true
        dns_policy     = "ClusterFirstWithHostNet"
        restart_policy = "Never"

        container {
          name    = "load-gen"
          image   = "curlimages/curl:8.8.0"
          command = ["/bin/sh", "-c"]
          args = [templatefile("${path.module}/../../otlp_load_generator.sh", {
            prefix           = "aks"
            service_name     = local.load_gen_service_name
            instance_id      = azurerm_kubernetes_cluster.cwagent.name
            endpoint         = "http://127.0.0.1:4318"
            duration_seconds = local.load_gen_duration_seconds
          })]
        }
      }
    }
  }

  wait_for_completion = true
  timeouts {
    create = "10m"
  }

  depends_on = [null_resource.restart_pods]
}

#####################################################################
# keda/karpenter stub emitters + sample app (containerinsights)
#####################################################################
resource "null_resource" "ci_extra_manifests" {
  count = local.is_ci ? 1 : 0
  provisioner "local-exec" {
    command = <<-EOT
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' apply -f '${path.module}/../../../${var.test_dir}/resources/keda_karpenter.yaml'
    EOT
  }
}

#####################################################################
# OTLP sender (containerinsights), ported from aws/amazon-cloudwatch-agent-test#810.
# An ordinary pod in the otlp-e2e namespace sends OTLP through the cloudwatch-agent Service to the
# chart's OTLP endpoint, which the chart serves by default from its otlp values. test/azure/aks/
# containerinsights/aks_otlp_test.go checks what arrives. It starts after restart_pods, so the telemetry
# goes to the agents running the image under test.
#####################################################################
resource "null_resource" "ci_otlp_sender" {
  count = local.is_ci ? 1 : 0
  provisioner "local-exec" {
    command     = <<-EOT
      set -euo pipefail
      KC='${local_sensitive_file.kubeconfig.filename}'
      kubectl --kubeconfig "$KC" create namespace otlp-e2e --dry-run=client -o yaml | kubectl --kubeconfig "$KC" apply -f -
      kubectl --kubeconfig "$KC" -n otlp-e2e create configmap otlp-e2e-sender \
        --from-file=sender.sh='${path.module}/../../otlp_service_sender.sh' --dry-run=client -o yaml | kubectl --kubeconfig "$KC" apply -f -
      kubectl --kubeconfig "$KC" apply -f '${path.module}/../../../${var.test_dir}/resources/otlp_sender.yaml'
      kubectl --kubeconfig "$KC" -n otlp-e2e rollout status deployment/otlp-e2e-app --timeout=5m
    EOT
    interpreter = ["/bin/bash", "-c"]
  }
  depends_on = [null_resource.restart_pods]
}

# The agent never deletes log groups. This deletes the OTLP log group on teardown. helm_release depends on this
# resource, so Terraform uninstalls the chart (and with it the agents that write the group) first, and nothing
# recreates the group after the delete. It runs on destroy, so it also runs when go test fails or is killed.
resource "null_resource" "ci_otlp_log_group_cleanup" {
  count = local.is_ci || local.is_filters ? 1 : 0

  triggers = {
    log_group = "/aws/cwagent/${azurerm_kubernetes_cluster.cwagent.name}/otlp"
    region    = var.region
  }
  provisioner "local-exec" {
    when    = destroy
    command = "aws logs delete-log-group --region ${self.triggers.region} --log-group-name ${self.triggers.log_group} || true"
  }
}

#####################################################################
# gpu-burn on gpumanaged (gpu) or gpuburn (gpudriver). Name, labels and
# container match terraform/eks/daemon/otel-gpu so the same checks apply.
# It keeps one GPU busy for an hour (the "3600" argument is seconds), longer than any test run, so
# the tests see non-zero utilisation. The pod label pod-color=magenta is what the tests look for on
# the chart's exporter series on both paths. On a managed pool the profiling series of AKS's host
# exporter have no pod mapping, and the tests assert that attribution is absent on them.
#####################################################################
resource "kubernetes_deployment_v1" "gpu_burn" {
  count = local.has_gpu ? 1 : 0
  metadata {
    name      = "multi-gpu-burn"
    namespace = "default"
  }
  spec {
    replicas = 1
    selector {
      match_labels = { app = "multi-gpu-burn" }
    }
    template {
      metadata {
        labels = {
          app                             = "multi-gpu-burn"
          "ci-test.example.com/pod-color" = "magenta"
        }
      }
      spec {
        node_selector = { "kubernetes.azure.com/agentpool" = local.gpu_burn_pool }
        toleration {
          key      = "sku"
          operator = "Exists"
          effect   = "NoSchedule"
        }
        toleration {
          key      = "nvidia.com/gpu"
          operator = "Exists"
          effect   = "NoSchedule"
        }
        # The image is pinned to the digest of the "latest" tag that the suite was tested with; the only other tag, 0.7,
        # is a different image.
        container {
          name  = "gpu-burn"
          image = "chrstnhntschl/gpu_burn@sha256:6396d2536507925f7dc888837073067ce93aaee42a12a93a5ab6c2d8bf3f336c"
          args  = ["3600"]
          resources {
            limits = { "nvidia.com/gpu" = "1" }
          }
        }
      }
    }
  }
  # Readiness is checked in gpu_workload_ready, so a stuck pod still leaves diagnostics and test results.
  wait_for_rollout = false
  # byo_recovery: the pool has no device plugin, so the pod could not be scheduled, until the GPU Operator is up.
  depends_on = [null_resource.gpu_node_pool, null_resource.byo_recovery]
}

# Waits for gpu-burn and the chart's dcgm-exporter pods, then for GPU metrics to reach
# CloudWatch, as terraform/eks/daemon/otel-gpu does.
# Fails fast: when the burn workload or the exporter is not ready within its limit, it prints the pod state
# and fails the apply at once, so a broken GPU setup shows a clear error instead of running into the job's
# 60-minute limit with no test report. The limits (burn 10 min, exporter pods appear 3 min, Ready 5 min) are
# well above a healthy run, so the worst case is 18 minutes of waiting. The apply stops here, so the
# diagnostics resource and the tests do not run; the state is printed in this step instead.
# The final "sleep 360" is a fixed wait, not a check: it gives the agent time to scrape, process and
# publish a few intervals of GPU metrics, so the tests query CloudWatch after the data exists. It only
# runs when everything above is ready.
resource "null_resource" "gpu_workload_ready" {
  count = local.has_gpu ? 1 : 0
  provisioner "local-exec" {
    command = <<-EOT
      gpu_setup_failed() {
        echo "GPU setup failed: $1"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' get pods -A -o wide || true
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default describe deployment/multi-gpu-burn || true
        ${local.kubectl} describe pod -l app.kubernetes.io/name=dcgm-exporter || true
        exit 1
      }
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default rollout status deployment/multi-gpu-burn --timeout=600s \
        || gpu_setup_failed "multi-gpu-burn is not ready after 10 minutes"
      found=""
      for i in $(seq 1 18); do
        if ${local.kubectl} get pod -l app.kubernetes.io/name=dcgm-exporter -o name | grep -q .; then found=yes; break; fi
        sleep 10
      done
      [ -n "$found" ] || gpu_setup_failed "no dcgm-exporter pod was created within 3 minutes"
      ${local.kubectl} wait pod -l app.kubernetes.io/name=dcgm-exporter --for=condition=Ready --timeout=300s \
        || gpu_setup_failed "dcgm-exporter pods are not Ready after 5 minutes"
      sleep 360
    EOT
  }
  depends_on = [null_resource.restart_pods, kubernetes_deployment_v1.gpu_burn]
}

#####################################################################
# Diagnostics: surface agent pod state and logs in the job output so
# delivery failures are debuggable after the cluster is destroyed.
#####################################################################
resource "null_resource" "agent_diagnostics" {
  provisioner "local-exec" {
    command = <<-EOT
      ${local.kubectl} get pods -o wide || true
      ${local.kubectl} logs daemonset/cloudwatch-agent --tail=200 --prefix || true
      %{~if local.otel_ci~}
      ${local.kubectl} logs deployment/cloudwatch-agent-cluster-scraper --tail=200 --prefix || true
      %{~endif~}
      # GPU state: which pool each node belongs to, whether AKS runs host DCGM on it, and where the
      # exporter, device plugin and gpu-burn pods landed. Explains a missing metric after destroy.
      %{~if local.has_gpu~}
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' get nodes \
        -L kubernetes.azure.com/agentpool,accelerator,kubernetes.azure.com/dcgm-exporter,nvidia.com/gpu.present || true
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' get pods -A -o wide \
        -l 'app.kubernetes.io/name in (dcgm-exporter,nvidia-device-plugin)' || true
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' get pods -n default -o wide -l app=multi-gpu-burn || true
      %{~endif~}
    EOT
  }

  depends_on = [null_resource.restart_pods, kubernetes_job_v1.otlp_load, null_resource.gpu_workload_ready, null_resource.standard_workload_ready, null_resource.filters_workload_ready, null_resource.attr_limit_workload_ready, null_resource.ci_otlp_sender]
}

#####################################################################
# Test workloads for the standard suite. They copy terraform/eks/daemon/otel, so the kube-state-metrics
# workload metrics (statefulset, job, cronjob, replicaset, deployment) have data and the tests have known
# workloads to compare against. The ones with a node selector land on the default pool, which carries the
# node-color=blue label in this suite.
#####################################################################
resource "kubernetes_deployment_v1" "nginx_test" {
  count = local.is_standard ? 1 : 0
  metadata {
    name      = "nginx-test"
    namespace = "default"
  }
  spec {
    replicas = 1
    selector { match_labels = { app = "nginx-test" } }
    template {
      metadata { labels = { app = "nginx-test" } }
      spec {
        container {
          name  = "nginx"
          image = "public.ecr.aws/nginx/nginx:latest"
          port { container_port = 80 }
        }
      }
    }
  }
  depends_on = [azurerm_kubernetes_cluster.cwagent]
}

resource "kubernetes_service_v1" "ksm_statefulset_headless" {
  count = local.is_standard ? 1 : 0
  metadata {
    name      = "ksm-test-statefulset"
    namespace = "default"
  }
  spec {
    cluster_ip = "None"
    selector   = { app = "ksm-test-statefulset" }
    port {
      port = 80
      name = "placeholder"
    }
  }
  depends_on = [azurerm_kubernetes_cluster.cwagent]
}

resource "kubernetes_stateful_set_v1" "ksm_statefulset" {
  count = local.is_standard ? 1 : 0
  metadata {
    name      = "ksm-test-statefulset"
    namespace = "default"
  }
  spec {
    replicas     = 1
    service_name = kubernetes_service_v1.ksm_statefulset_headless[0].metadata[0].name
    selector { match_labels = { app = "ksm-test-statefulset" } }
    template {
      metadata { labels = { app = "ksm-test-statefulset" } }
      spec {
        node_selector = { "ci-test.example.com/node-color" = "blue" }
        container {
          name  = "pause"
          image = "registry.k8s.io/pause:3.9"
          resources { requests = { cpu = "10m", memory = "16Mi" } }
        }
      }
    }
  }
}

resource "kubernetes_cron_job_v1" "ksm_cronjob" {
  count = local.is_standard ? 1 : 0
  metadata {
    name      = "ksm-test-cronjob"
    namespace = "default"
  }
  spec {
    schedule                      = "*/5 * * * *"
    successful_jobs_history_limit = 1
    failed_jobs_history_limit     = 1
    job_template {
      metadata {}
      spec {
        template {
          metadata { labels = { app = "ksm-test-cronjob" } }
          spec {
            node_selector  = { "ci-test.example.com/node-color" = "blue" }
            restart_policy = "Never"
            container {
              name    = "echo"
              image   = "busybox:1.36"
              command = ["echo", "ksm-test"]
              resources { requests = { cpu = "10m", memory = "16Mi" } }
            }
          }
        }
      }
    }
  }
  depends_on = [azurerm_kubernetes_cluster.cwagent]
}

resource "kubernetes_job_v1" "ksm_job" {
  count = local.is_standard ? 1 : 0
  metadata {
    name      = "ksm-test-job"
    namespace = "default"
  }
  spec {
    ttl_seconds_after_finished = 86400
    template {
      metadata { labels = { app = "ksm-test-job" } }
      spec {
        node_selector  = { "ci-test.example.com/node-color" = "blue" }
        restart_policy = "Never"
        container {
          name    = "echo"
          image   = "busybox:1.36"
          command = ["echo", "ksm-test"]
          resources { requests = { cpu = "10m", memory = "16Mi" } }
        }
      }
    }
  }
  depends_on = [azurerm_kubernetes_cluster.cwagent]
}

# The kubernetes provider has no ReplicaSet resource, so apply one with kubectl.
resource "null_resource" "ksm_replicaset" {
  count      = local.is_standard ? 1 : 0
  depends_on = [azurerm_kubernetes_cluster.cwagent, local_sensitive_file.kubeconfig]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' apply -f -
      apiVersion: apps/v1
      kind: ReplicaSet
      metadata:
        name: ksm-test-replicaset
        namespace: default
      spec:
        replicas: 1
        selector:
          matchLabels:
            app: ksm-test-replicaset
        template:
          metadata:
            labels:
              app: ksm-test-replicaset
          spec:
            nodeSelector:
              ci-test.example.com/node-color: blue
            containers:
            - name: pause
              image: registry.k8s.io/pause:3.9
              resources:
                requests:
                  cpu: 10m
                  memory: 16Mi
      EOF
    EOT
  }
}

# Waits for the workloads, then 360 s for metrics to reach CloudWatch before go test. The EKS stack waits 240 s,
# but here the chart's default agent image runs for a minute or two before update_image swaps in the image
# under test, and its series stay visible to queries for about 5 minutes. With 240 s the tests saw both
# builds (different cloud.platform spelling and host.name); the GPU suites wait 360 s and saw only one.
# A workload that is not ready does not stop the apply, so diagnostics and test results still appear.
resource "null_resource" "standard_workload_ready" {
  count = local.is_standard ? 1 : 0
  provisioner "local-exec" {
    command = <<-EOT
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default rollout status deployment/nginx-test --timeout=300s \
        || echo "nginx-test not ready; continuing to diagnostics and tests"
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default rollout status statefulset/ksm-test-statefulset --timeout=300s \
        || echo "ksm-test-statefulset not ready; continuing to diagnostics and tests"
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default wait --for=condition=complete job/ksm-test-job --timeout=300s \
        || echo "ksm-test-job not complete; continuing to diagnostics and tests"
      sleep 360
    EOT
  }
  depends_on = [
    null_resource.restart_pods,
    kubernetes_deployment_v1.nginx_test,
    kubernetes_stateful_set_v1.ksm_statefulset,
    kubernetes_cron_job_v1.ksm_cronjob,
    kubernetes_job_v1.ksm_job,
    null_resource.ksm_replicaset,
  ]
}

#####################################################################
# Test workloads for the filters suite. They copy terraform/eks/daemon/otel-filters: one logging
# deployment per namespace with one pod on each of the 2 nodes (so every node agent sees a kept and a
# dropped namespace), each with an OTLP sender container that posts through the cloudwatch-agent Service,
# the pod labels the podLabels filter keeps or drops, stand-in vLLM and Knative servers, and a host log
# writer. The tests read their output from CloudWatch.
#####################################################################
resource "null_resource" "filters_workloads" {
  for_each   = local.is_filters ? toset(local.filters_namespaces) : toset([])
  depends_on = [local_sensitive_file.kubeconfig, azurerm_kubernetes_cluster.cwagent]
  provisioner "local-exec" {
    command     = <<-EOT
      set -e
      KC='${local_sensitive_file.kubeconfig.filename}'
      kubectl --kubeconfig "$KC" create namespace ${each.key} --dry-run=client -o yaml | kubectl --kubeconfig "$KC" apply -f -
      kubectl --kubeconfig "$KC" -n ${each.key} create configmap otlp-e2e-sender \
        --from-file=sender.sh=${local.filters_sender_script} --dry-run=client -o yaml | kubectl --kubeconfig "$KC" apply -f -
      cat <<'EOF' | kubectl --kubeconfig "$KC" apply -f -
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: filters-e2e
        namespace: ${each.key}
      spec:
        replicas: 2
        selector:
          matchLabels:
            app: filters-e2e
        template:
          metadata:
            labels:
              app: filters-e2e
              filters-e2e-keep-a: v
              filters-e2e-keep-secret: v
              filters-e2e-other: v
              filters-e2e.example.com/keep-x: v
              filters-e2e-keep-secret-x: v
              app-extra: v
          spec:
            affinity:
              podAntiAffinity:
                requiredDuringSchedulingIgnoredDuringExecution:
                - labelSelector:
                    matchLabels:
                      app: filters-e2e
                  topologyKey: kubernetes.io/hostname
            containers:
            - name: logger
              image: busybox:1.36
              command: ["sh", "-c", "while true; do echo otel-filters-e2e ${each.key}; sleep 5; done"]
              resources:
                requests:
                  cpu: 10m
                  memory: 16Mi
            - name: otlp-sender
              image: curlimages/curl:8.8.0
              command: ["sh", "/sender/sender.sh"]
              env:
              - name: OTLP_CASE
                value: ${each.key}
              - name: OTLP_METRICS
                value: otlp_e2e_requests otlp_e2e_unlisted
              resources:
                requests:
                  cpu: 10m
                  memory: 16Mi
              volumeMounts:
              - name: sender
                mountPath: /sender
            volumes:
            - name: sender
              configMap:
                name: otlp-e2e-sender
      EOF
      kubectl --kubeconfig "$KC" -n ${each.key} rollout status deployment/filters-e2e --timeout=5m
    EOT
    interpreter = ["/bin/bash", "-c"]
  }
}

# Stand-in inference servers: each pod looks like a KServe predictor in Serverless mode. The vLLM scrape keeps
# the kserve-container of a pod with the serving.kserve.io/inferenceservice label and component=predictor; the
# Knative data plane scrape keeps the port named http-usermetric of a pod with the serving.knative.dev/revision
# label. Each container is nginx serving a fixed Prometheus text file at /metrics.
resource "null_resource" "filters_inference_stubs" {
  for_each   = local.is_filters ? toset(local.filters_inference_namespaces) : toset([])
  depends_on = [null_resource.filters_workloads]
  provisioner "local-exec" {
    command     = <<-EOT
      set -e
      KC='${local_sensitive_file.kubeconfig.filename}'
      cat <<'EOF' | kubectl --kubeconfig "$KC" apply -f -
      apiVersion: v1
      kind: ConfigMap
      metadata:
        name: filters-e2e-inference
        namespace: ${each.key}
      data:
        vllm.conf: |
          events {}
          http {
            access_log off;
            default_type "text/plain; version=0.0.4";
            server {
              listen 8080;
              root /stub/vllm;
            }
          }
        knative.conf: |
          events {}
          http {
            access_log off;
            default_type "text/plain; version=0.0.4";
            server {
              listen 9091;
              root /stub/knative;
            }
          }
        vllm-metrics: |
          # HELP vllm:num_requests_running Number of requests in model execution batches.
          # TYPE vllm:num_requests_running gauge
          vllm:num_requests_running{model_name="filters-e2e"} 1
        knative-metrics: |
          # HELP revision_request_count The number of requests that are routed to queue-proxy.
          # TYPE revision_request_count counter
          revision_request_count{response_code="200"} 1
      ---
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: filters-e2e-inference
        namespace: ${each.key}
      spec:
        replicas: 2
        selector:
          matchLabels:
            app: filters-e2e-inference
        template:
          metadata:
            labels:
              app: filters-e2e-inference
              component: predictor
              serving.kserve.io/inferenceservice: filters-e2e
              serving.knative.dev/revision: filters-e2e-00001
          spec:
            affinity:
              podAntiAffinity:
                requiredDuringSchedulingIgnoredDuringExecution:
                - labelSelector:
                    matchLabels:
                      app: filters-e2e-inference
                  topologyKey: kubernetes.io/hostname
            containers:
            - name: kserve-container
              image: nginx:1.27-alpine
              command: ["nginx", "-c", "/stub/vllm.conf", "-g", "daemon off;"]
              ports:
              - containerPort: 8080
              resources:
                requests:
                  cpu: 10m
                  memory: 16Mi
              volumeMounts:
              - name: stub
                mountPath: /stub
            - name: queue-proxy
              image: nginx:1.27-alpine
              command: ["nginx", "-c", "/stub/knative.conf", "-g", "daemon off;"]
              ports:
              - name: http-usermetric
                containerPort: 9091
              resources:
                requests:
                  cpu: 10m
                  memory: 16Mi
              volumeMounts:
              - name: stub
                mountPath: /stub
            volumes:
            - name: stub
              configMap:
                name: filters-e2e-inference
                items:
                - key: vllm.conf
                  path: vllm.conf
                - key: knative.conf
                  path: knative.conf
                - key: vllm-metrics
                  path: vllm/metrics
                - key: knative-metrics
                  path: knative/metrics
      EOF
      kubectl --kubeconfig "$KC" -n ${each.key} rollout status deployment/filters-e2e-inference --timeout=5m
    EOT
    interpreter = ["/bin/bash", "-c"]
  }
}

# Host log writer: a marker line in /var/log/messages on every node, so the host logs pipeline has data.
# The namespace is not in the namespaces include list, so its own metrics and logs are dropped.
resource "null_resource" "filters_host_log_writer" {
  count      = local.is_filters ? 1 : 0
  depends_on = [local_sensitive_file.kubeconfig, azurerm_kubernetes_cluster.cwagent]
  provisioner "local-exec" {
    command     = <<-EOT
      set -e
      KC='${local_sensitive_file.kubeconfig.filename}'
      cat <<'EOF' | kubectl --kubeconfig "$KC" apply -f -
      apiVersion: v1
      kind: Namespace
      metadata:
        name: filters-host
      ---
      apiVersion: apps/v1
      kind: DaemonSet
      metadata:
        name: filters-e2e-host
        namespace: filters-host
      spec:
        selector:
          matchLabels:
            app: filters-e2e-host
        template:
          metadata:
            labels:
              app: filters-e2e-host
          spec:
            containers:
            - name: writer
              image: busybox:1.36
              command: ["sh", "-c", "while true; do echo otel-filters-e2e host >> /host/messages; sleep 5; done"]
              resources:
                requests:
                  cpu: 10m
                  memory: 16Mi
              volumeMounts:
              - name: messages
                mountPath: /host/messages
            volumes:
            - name: messages
              hostPath:
                path: /var/log/messages
                type: FileOrCreate
      EOF
      kubectl --kubeconfig "$KC" -n filters-host rollout status daemonset/filters-e2e-host --timeout=5m
    EOT
    interpreter = ["/bin/bash", "-c"]
  }
}

# Waits 360 s for the workloads' telemetry to reach CloudWatch before go test (see standard_workload_ready).
resource "null_resource" "filters_workload_ready" {
  count = local.is_filters ? 1 : 0
  provisioner "local-exec" {
    command = "sleep 360"
  }
  depends_on = [
    null_resource.restart_pods,
    null_resource.filters_workloads,
    null_resource.filters_inference_stubs,
    null_resource.filters_host_log_writer,
  ]
}

#####################################################################
# attr_limit suite: label the 3 nodes, then run one nginx pod on each.
#####################################################################
resource "null_resource" "attr_limit_node_labels" {
  count      = local.is_attr_limit ? 1 : 0
  depends_on = [local_sensitive_file.kubeconfig, azurerm_kubernetes_cluster.cwagent]
  provisioner "local-exec" {
    command     = <<-EOT
      set -euo pipefail
      KC='${local_sensitive_file.kubeconfig.filename}'
      # Wait for the 3 nodes of the default pool to register.
      for i in $(seq 1 60); do
        [ "$(kubectl --kubeconfig "$KC" get nodes --no-headers 2>/dev/null | grep -c ' Ready ')" -ge 3 ] && break
        sleep 10
      done
      NODES=($(kubectl --kubeconfig "$KC" get nodes -o name | sort))
      [ "$${#NODES[@]}" -ge 3 ] || { echo "want 3 nodes, got $${#NODES[@]}" >&2; exit 1; }
      kubectl --kubeconfig "$KC" label --overwrite "$${NODES[0]}" ${join(" ", [for k, v in local.al_labels.low : "${k}=${v}"])}
      kubectl --kubeconfig "$KC" label --overwrite "$${NODES[1]}" ${join(" ", [for k, v in local.al_labels.mid : "${k}=${v}"])}
      kubectl --kubeconfig "$KC" label --overwrite "$${NODES[2]}" ${join(" ", [for k, v in local.al_labels.high : "${k}=${v}"])}
    EOT
    interpreter = ["/bin/bash", "-c"]
  }
}

resource "null_resource" "attr_limit_nginx" {
  for_each   = local.is_attr_limit ? toset(["low", "mid", "high"]) : toset([])
  depends_on = [null_resource.attr_limit_node_labels]
  provisioner "local-exec" {
    command     = <<-EOT
      set -euo pipefail
      KC='${local_sensitive_file.kubeconfig.filename}'
      cat <<EOF | kubectl --kubeconfig "$KC" apply -f -
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: attr-limit-nginx-${each.key}
        namespace: default
      spec:
        replicas: 1
        selector:
          matchLabels:
            app: attr-limit-nginx-${each.key}
        template:
          metadata:
            labels:
              app: attr-limit-nginx-${each.key}
      ${local.al_extra_pod_labels_yaml[each.key]}
          spec:
            nodeSelector:
              ci-test.example.com/attr-limit-node: node-${each.key}
            containers:
            - name: nginx
              image: public.ecr.aws/nginx/nginx:latest
              ports:
              - containerPort: 80
      EOF
      kubectl --kubeconfig "$KC" -n default rollout status deployment/attr-limit-nginx-${each.key} --timeout=5m
    EOT
    interpreter = ["/bin/bash", "-c"]
  }
}

# Waits 360 s for the workloads' telemetry to reach CloudWatch before go test (see standard_workload_ready).
resource "null_resource" "attr_limit_workload_ready" {
  count = local.is_attr_limit ? 1 : 0
  provisioner "local-exec" {
    command = "sleep 360"
  }
  depends_on = [null_resource.restart_pods, null_resource.attr_limit_nginx]
}

#####################################################################
# Run Go integration test from the runner (validates CloudWatch)
#####################################################################
resource "null_resource" "integration_test" {
  provisioner "local-exec" {
    working_dir = "${path.module}/../../../"
    command     = <<-EOT
      go test -tags integration ${var.test_dir} -p 1 -timeout 30m \
        -computeType=AKS \
        -region=${var.region} \
        -cwaCommitSha=${var.cwa_github_sha} \
        -aksClusterName=${azurerm_kubernetes_cluster.cwagent.name} \
        -azureLocation=${var.azure_location} \
        -azureVMSize=${local.has_gpu ? var.aks_gpu_vm_size : var.aks_node_vm_size} \
        -azureResourceGroup=${azurerm_kubernetes_cluster.cwagent.node_resource_group} \
        -v
      rc=$?
      # On a failed run, print what the agent logged about resource detection (the aks and azure detectors
      # call the Azure metadata service and ignore its errors, so a failure is otherwise silent) and the
      # pod state. The cluster is destroyed right after, so this is the only record of it.
      if [ $rc -ne 0 ]; then
        echo "=== go test failed (exit $rc): agent diagnostics ==="
        # KUBECONFIG is absolute; the relative kubeconfig path in local.kubectl does not resolve from here.
        k="kubectl --kubeconfig=$KUBECONFIG -n ${local.namespace}"
        $k get pods -o wide || true
        for pod in $($k get pods -o name | grep cloudwatch-agent); do
          echo "--- $pod: started at / detections that reported azure.vm ---"
          $k get "$pod" -o jsonpath='{.status.startTime}{"\n"}' || true
          $k logs "$pod" --tail=-1 | grep 'detected resource information' | grep -c '"cloud.platform":"azure.vm"' || true
          echo "--- $pod: what each pipeline detected (pipeline, platform, provider, vm size) ---"
          $k logs "$pod" --tail=-1 | grep 'detected resource information' \
            | sed -E 's/.*"otelcol.pipeline.id":"([^"]*)".*"resource":(.*)/\1 \2/' \
            | sed -E 's/"(azure.resourcegroup.name|azure.vm.name|azure.vm.scaleset.name|cloud.account.id|host.id|host.name)":"[^"]*",?//g' \
            | sort | uniq -c || true
          echo "--- $pod: resource detection, Azure metadata and errors ---"
          $k logs "$pod" --tail=-1 | grep -iE 'resourcedetection|detector|azure|aks|imds|metadata|cloud\.platform|error|warn' | tail -n 80 || true
        done
      fi
      exit $rc
    EOT

    environment = {
      AWS_REGION = var.region
      KUBECONFIG = abspath(local_sensitive_file.kubeconfig.filename)
    }
  }

  depends_on = [
    null_resource.restart_pods,
    kubernetes_job_v1.otlp_load,
    null_resource.ci_extra_manifests,
    null_resource.ci_otlp_sender,
    null_resource.gpu_workload_ready,
    null_resource.standard_workload_ready,
    null_resource.filters_workload_ready,
    null_resource.attr_limit_workload_ready,
    null_resource.agent_diagnostics,
  ]
}
