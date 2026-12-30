// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

module "common" {
  source = "../../common"
}

#####################################################################
# GKE cluster (its OIDC issuer is what AWS trusts for cross-cloud web-identity)
#####################################################################
# GKE always serves the cluster's OIDC discovery document and projects service-account
# tokens; there is no issuer opt-in flag to set.
# local.is_standard/is_filters/is_attr_limit select the current suite -- defined in the Helm-install
# locals block below, next to suite_helm_values, so every suite switch lives in one place. This
# resource only reads them.
resource "google_container_cluster" "cwagent" {
  name = "cwa-gke-integ-${module.common.testing_id}"
  # standard and attr_limit: regional (local.gcp_region, e.g. "us-east1"), not zonal. On a regional GKE
  # cluster, the gcp resourcedetection provider sets a real cloud.region on the node-agent pipeline but
  # not cloud.availability_zone -- the reverse of a zonal cluster, which gets availability_zone but not
  # region; confirmed directly from the agent's own log ("detected resource information",
  # internal/resourcedetection.go:209, runs 46886383054 and 46917238956, 2026-12-02). A regional
  # cluster's control plane is replicated across the region's zones, but this doesn't change
  # TestControlPlaneSingleInstance's result: confirmed on run 46917238956 that GKE's apiserver still
  # reports a single service.instance.id regardless. node_locations pins actual node placement to the
  # single zone var.gcp_zone regardless, so this doesn't change node count. filters and the base otlp
  # suite stay zonal, not because of any incompatibility with a regional cluster -- confirmed neither
  # has any test touching cloud.region or cloud.availability_zone at all -- but because nothing in
  # either needs it yet. That condition is left open rather than made unconditional specifically so
  # either suite can add itself here if a future test needs the regional behavior.
  location       = (local.is_standard || local.is_attr_limit) ? local.gcp_region : var.gcp_zone
  node_locations = (local.is_standard || local.is_attr_limit) ? [var.gcp_zone] : null
  # gpu_dra needs GKE 1.35+ (Standard mode) for DRA support; pinned here only when the caller hasn't
  # already chosen a version, so an explicit var.kubernetes_version always wins.
  min_master_version = local.is_gpu_dra && var.kubernetes_version == null ? "1.35" : var.kubernetes_version
  network            = var.gcp_network_name
  subnetwork         = var.gcp_subnetwork_name

  # The default/first pool doubles as the attr_limit suite's "low" node (1 node, its own label set);
  # every other suite uses var.gke_node_count (1), except filters, which needs 2 (one agent per node,
  # so every node agent sees a kept and a dropped namespace -- matches EKS's otel-filters node group).
  initial_node_count = local.is_filters ? 2 : var.gke_node_count

  # The google provider defaults this to true, which would make terraform destroy fail.
  deletion_protection = false

  # Terraform drives the cluster over the public API server, so restrict it to the runner that created it.
  # runner_ip is required, so there is no path where this silently ends up open to all.
  master_authorized_networks_config {
    cidr_blocks {
      cidr_block = var.runner_ip
    }
  }

  node_config {
    machine_type = var.gke_node_machine_type
    disk_size_gb = 50
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]

    # Per-suite node labels on the default pool. standard pins its test workloads to a node-color
    # label, as the EKS stack does with its node group (the EKS value is "blue"); filters' labels are
    # fixtures for the chart's otelFilters (nodeLabels.include/exclude), copied from
    # terraform/eks/daemon/otel-filters/main.tf's local.node_labels -- the two karpenter.k8s.aws keys
    # are fixtures too (no Karpenter runs on this cluster; EKS's own comment notes the same).
    #
    # attr_limit's labels do NOT go here: GKE's node_config.labels has a 1024-byte cap on combined
    # key/value pairs (confirmed against a real apply -- "low"'s 117 labels hit "googleapi: Error 400:
    # Cluster.node_config.labels must contain less than 1024 bytes of key/value pairs"), well under
    # what low (117 labels) and mid (129) need. They're applied instead via kubectl against the live
    # Node objects after creation (null_resource.attr_limit_node_labels, below) -- the Kubernetes API
    # has no such cap, only GKE's node-pool-create API does -- which keeps EKS's exact key names and
    # calibrated padding counts (108/120/20) intact rather than forcing a GKE-specific recalibration.
    labels = (
      local.is_standard ? { "ci-test.example.com/node-color" = "blue" } :
      local.is_filters ? local.filters_node_labels :
      {}
    )
  }
}

#####################################################################
# AWS IAM: trust GKE OIDC issuer for cross-cloud federation
#####################################################################
locals {
  # GKE serves the issuer at this deterministic URL; the cluster resource does not export it
  # as an attribute. Referencing the resource's name/location makes everything derived from
  # this URL wait for the cluster, so the discovery endpoint is live before it is read.
  gke_oidc_issuer_url = "https://container.googleapis.com/v1/projects/${var.gcp_project}/locations/${google_container_cluster.cwagent.location}/clusters/${google_container_cluster.cwagent.name}"
}

data "tls_certificate" "gke_oidc" {
  url = local.gke_oidc_issuer_url
}

resource "aws_iam_openid_connect_provider" "gke" {
  url             = local.gke_oidc_issuer_url
  client_id_list  = ["sts.amazonaws.com"]
  thumbprint_list = [data.tls_certificate.gke_oidc.certificates[0].sha1_fingerprint]
}

locals {
  gke_oidc_issuer_host = replace(local.gke_oidc_issuer_url, "https://", "")
  namespace            = "amazon-cloudwatch"
  service_account_name = "cloudwatch-agent"
  cwagent_role_name    = "cwa-gke-integ-role-${module.common.testing_id}"
}

data "aws_iam_policy_document" "cwagent_assume_role" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRoleWithWebIdentity"]

    principals {
      type        = "Federated"
      identifiers = [aws_iam_openid_connect_provider.gke.arn]
    }

    condition {
      test     = "StringEquals"
      variable = "${local.gke_oidc_issuer_host}:sub"
      values   = ["system:serviceaccount:${local.namespace}:${local.service_account_name}"]
    }

    condition {
      test     = "StringEquals"
      variable = "${local.gke_oidc_issuer_host}:aud"
      values   = ["sts.amazonaws.com"]
    }
  }

}

resource "aws_iam_role" "cwagent" {
  name               = local.cwagent_role_name
  assume_role_policy = data.aws_iam_policy_document.cwagent_assume_role.json
}

# The agent's own writes come from the same AWS-managed policy customers are told to use, so a green run
# also proves that documented policy is sufficient over the GKE projected-token path.
resource "aws_iam_role_policy_attachment" "cwagent_server_policy" {
  role       = aws_iam_role.cwagent.name
  policy_arn = "arn:aws:iam::aws:policy/CloudWatchAgentServerPolicy"
}

# No inline policy: the GKE test binary runs on the runner under its own credentials, so this role needs
# agent writes only -- and CloudWatchAgentServerPolicy alone covers them, OTLP traces included.

#####################################################################
# ECR pull secret: GKE nodes cannot pull the integration-test image from
# private ECR on their own, and the chart has no imagePullSecrets value.
#####################################################################
# The 12h auth token is fetched here with the runner's AWS credentials rather
# than passed in as a variable, which cannot survive the workflow's shell quoting.
# The integration-test image is published to us-west-2 only, while the job's
# CloudWatch region may differ -- pin the registry host to the ECR region.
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
# GKE has no ready-made kubeconfig attribute, so build a static one from the cluster
# endpoint and the caller's ADC bearer token (valid ~1h, longer than a run) -- kubectl
# then needs no gcloud auth plugin on the machine running terraform.
resource "local_sensitive_file" "kubeconfig" {
  content = yamlencode({
    apiVersion = "v1"
    kind       = "Config"
    clusters = [{
      name = google_container_cluster.cwagent.name
      cluster = {
        server                       = "https://${google_container_cluster.cwagent.endpoint}"
        "certificate-authority-data" = google_container_cluster.cwagent.master_auth[0].cluster_ca_certificate
      }
    }]
    users = [{
      name = "terraform"
      user = {
        token = data.google_client_config.current.access_token
      }
    }]
    contexts = [{
      name = google_container_cluster.cwagent.name
      context = {
        cluster = google_container_cluster.cwagent.name
        user    = "terraform"
      }
    }]
    "current-context" = google_container_cluster.cwagent.name
  })
  filename        = "${path.module}/kubeconfig"
  file_permission = "0600"
}

#####################################################################
# Helm chart install
#####################################################################
locals {
  kubectl = "kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n ${local.namespace}"

  # ---- Which test suite this run is for -------------------------------------------------------
  # The same stack serves every GKE suite. var.test_dir selects the suite, and the flags below switch
  # the optional resources on or off with `count`.
  #   test_dir = ./test/gcp/gke             OTLP: default:otel agent plus a load generator
  #   test_dir = ./test/gcp/gke/standard    OTel Container Insights checked in depth, with test workloads
  #   test_dir = ./test/gcp/gke/filters     otelFilters (namespaces/metricNames/podLabels/nodeLabels)
  #   test_dir = ./test/gcp/gke/attr_limit  the attribute-limit processor, 3 differently-labeled nodes
  #   test_dir = ./test/gcp/gke/gpu_filters otelFilters on a multi-GPU node, DCGM metrics
  #   test_dir = ./test/gcp/gke/gpu         DCGM metrics on an idle single-GPU node and a busy multi-GPU node
  #   test_dir = ./test/gcp/gke/gpu_dra     DCGM metrics with GPUs allocated via Dynamic Resource Allocation
  #   test_dir = ./test/gcp/gke/gpu_managed DCGM metrics via GKE's own auto-managed driver + device plugin
  #   test_dir = ./test/gcp/gke/gpu_operator DCGM metrics with the driver, toolkit and device plugin all installed by the NVIDIA GPU Operator (Ubuntu nodes)
  is_standard     = var.test_dir == "./test/gcp/gke/standard"
  is_filters      = var.test_dir == "./test/gcp/gke/filters"
  is_attr_limit   = var.test_dir == "./test/gcp/gke/attr_limit"
  is_gpu_filters  = var.test_dir == "./test/gcp/gke/gpu_filters"
  is_gpu          = var.test_dir == "./test/gcp/gke/gpu"
  is_gpu_dra      = var.test_dir == "./test/gcp/gke/gpu_dra"
  is_gpu_managed  = var.test_dir == "./test/gcp/gke/gpu_managed"
  is_gpu_operator = var.test_dir == "./test/gcp/gke/gpu_operator"

  # All three self-managed-driver GPU suites need the multi-GPU node pool. Only gpu_filters and gpu
  # additionally need the device plugin -- gpu_dra replaces it with the DRA driver, a different chart
  # entirely (helm_release.nvidia_dra_driver). gpu_managed is deliberately NOT part of this group: it
  # uses GKE's own auto-managed driver/device-plugin/dcgm-exporter instead of any of our own
  # self-installed machinery, on its own separate node pool (google_container_node_pool.gpu_managed).
  gpu_suite           = local.is_gpu_filters || local.is_gpu || local.is_gpu_dra
  needs_device_plugin = local.is_gpu_filters || local.is_gpu

  # All three GPU suites use gpu-driver-version=disabled (a hard requirement for gpu_dra; kept uniform
  # for gpu_filters/gpu too, since GKE's auto-managed mode (DEFAULT/LATEST) bundles driver-install and
  # device-plugin into the same pod -- confirmed no way to get the driver installed that way while still
  # keeping our own chart's device-plugin/dcgm-exporter in the test path). Driver install is instead done
  # via null_resource.nvidia_driver_installer, which runs GKE's own real driver-installation tool
  # (cos-gpu-installer) directly, rather than relying on GKE's bundled wrapper (which only runs that tool
  # when gke-no-default-nvidia-gpu-device-plugin is unset).
  gke_driver_version = "INSTALLATION_DISABLED"

  # One gpu-burn pod per namespace, each with 1 of the GPU node's 2 GPUs -- both GPUs claimed, none
  # idle (EKS's original 4-GPU design left 2 GPUs genuinely idle as extra coverage; dropped along with
  # the accelerator count, see gke_gpu_accelerator_count's own comment). otelFilters.namespaces.exclude
  # has gpu-drop, so the chart keeps the gpu-drop GPU's metrics and removes their pod, namespace and
  # container.
  gpu_burn_namespaces = local.is_gpu_filters ? ["gpu-keep", "gpu-drop"] : []

  # The region var.gcp_zone (e.g. "us-east1-c") belongs to, by GCP's own <region>-<letter> zone-naming
  # convention -- same derivation as the Go regionFromZone() helper in the test code. Used to make the
  # standard and attr_limit suites' cluster regional (see google_container_cluster.cwagent's own comment
  # above).
  gcp_region = replace(var.gcp_zone, "/-[a-z]$/", "")

  # Must match serviceName in test/gcp/gke/gke_test.go -- the test derives the expected log stream
  # and the trace query filter from it.
  load_gen_service_name     = "gke-otlp-test-service"
  load_gen_duration_seconds = 180

  # ---- filters suite: namespaces, node labels, otelFilters config ------------------------------
  # Copied from terraform/eks/daemon/otel-filters/main.tf (EKS), whose otelFilters values and
  # workloads these exactly match -- see filters_test.go's own comment for what each list proves.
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

  # ---- attr_limit suite: sentinel/padding node labels, 3 node tiers -----------------------------
  # Copied from terraform/eks/daemon/otel-attr-limit/main.tf (EKS). Tier 4 (eks.amazonaws.com/*) is
  # kept as a literal fixture, same as AKS's own port: EKS sets these natively, GKE has no equivalent,
  # so the "should have been dropped" checks pass vacuously -- not a workaround to clean up later, the
  # same thing AKS already did for the same reason.
  #
  al_tier1_sentinels = { "helm.sh/chart" = "test-chart", "release" = "test-release" }
  al_tier2_sentinels = { "pod-template-generation" = "1" }
  al_tier3_sentinels = { "karpenter.sh/sentinel-known" = "v", "nvidia.com/sentinel-known" = "v" }
  al_tier4_sentinels = { "eks.amazonaws.com/capacityType" = "ON_DEMAND", "eks.amazonaws.com/nodegroup" = "attr-limit" }
  al_tier6_sentinels = { "ci-test.example.com/sentinel-customer-a" = "v", "ci-test.example.com/sentinel-customer-b" = "v" }

  al_common_sentinels = merge(
    local.al_tier1_sentinels, local.al_tier2_sentinels, local.al_tier3_sentinels,
    local.al_tier4_sentinels, local.al_tier6_sentinels,
  )

  al_pad_20  = { for i in range(1, 21) : "ci-test.example.com/pad-${format("%03d", i)}" => "v" }
  al_pad_108 = { for i in range(1, 109) : "ci-test.example.com/pad-${format("%03d", i)}" => "v" }
  al_pad_120 = { for i in range(1, 121) : "ci-test.example.com/pad-${format("%03d", i)}" => "v" }

  al_labels = {
    low = merge(local.al_common_sentinels, local.al_pad_108, {
      "ci-test.example.com/node-color"      = "white"
      "ci-test.example.com/attr-limit-node" = "node-low"
    })
    mid = merge(local.al_common_sentinels, local.al_pad_120, {
      "ci-test.example.com/node-color"      = "white"
      "ci-test.example.com/attr-limit-node" = "node-mid"
    })
    high = merge(local.al_common_sentinels, local.al_pad_20, {
      "ci-test.example.com/node-color"      = "white"
      "ci-test.example.com/attr-limit-node" = "node-high"
    })
  }

  # 135 padding pod labels + the 3 explicit ones (app, app.kubernetes.io/part-of, aaa-sentinel-pod) =
  # 138 pod labels on the "high" nginx deployment -- see attribute_limit_test.go's own comment for why
  # (tier 1-6 node labels all drop by "high", so the processor reaches tier 7/8 pod pruning).
  al_high_pod_padding = { for i in range(1, 136) : "ci-test.example.com/pod-pad-${format("%03d", i)}" => "v" }
  al_extra_pod_labels = {
    low = {}
    mid = {}
    high = merge(local.al_high_pod_padding, {
      "app.kubernetes.io/part-of"            = "attr-limit-test"
      "ci-test.example.com/aaa-sentinel-pod" = "v"
    })
  }

  # Chart values that differ per suite, keyed by test_dir, merged over the common values below.
  # Application Signals and container logs stay off for every suite: Application Signals has no GKE
  # support in the chart, and the chart's fluent-bit has no GKE web-identity wiring.
  suite_helm_values = {
    "./test/gcp/gke" = {
      "agent.config"                  = "default:otel"
      "otelContainerInsights.enabled" = "false"
    }
    "./test/gcp/gke/standard" = {
      "otelContainerInsights.enabled"      = "true"
      "otelContainerInsights.logs.enabled" = "true"
    }
    "./test/gcp/gke/filters" = {
      "otelContainerInsights.enabled"      = "true"
      "otelContainerInsights.logs.enabled" = "true"
    }
    "./test/gcp/gke/attr_limit" = {
      "otelContainerInsights.enabled" = "true"
    }
    "./test/gcp/gke/gpu_filters" = { "otelContainerInsights.enabled" = "true" }
    "./test/gcp/gke/gpu"         = { "otelContainerInsights.enabled" = "true" }
    "./test/gcp/gke/gpu_dra"     = { "otelContainerInsights.enabled" = "true" }
    # No dcgm-exporter driver overrides in any GPU suite: the chart mounts the GKE driver and runs the
    # exporter privileged by default on GKE.
    "./test/gcp/gke/gpu_managed" = {
      "otelContainerInsights.enabled" = "true"
    }
    # Nothing is overridden for the driver: the suite asks whether the chart's defaults work when the GPU
    # Operator installs the driver. The one value, a pod annotation, is in local.gpu_operator_chart_values_yaml.
    "./test/gcp/gke/gpu_operator" = {
      "otelContainerInsights.enabled" = "true"
    }
  }

  # Chart values of the gpu_operator suite that are not plain key=value pairs. The GPU Operator's driver
  # lives in its own driver container, not under /home/kubernetes/bin/nvidia, so the exporter pod gets the
  # driver libraries through the Operator's NRI plugin, which injects them into a pod that asks by
  # annotation. The chart copies the annotation from the DcgmExporter resource onto the pod.
  gpu_operator_chart_values_yaml = <<-EOT
    dcgmExporter:
      podAnnotations:
        nvidia.cdi.k8s.io/container.dcgm-exporter: "management.nvidia.com/gpu=all"
  EOT

  # NVIDIA GPU Operator values for the gpu_operator suite.
  #  - dcgm and dcgmExporter off: a second exporter on the same GPU would compete with the chart's.
  #  - cdi + nriPluginEnabled: the toolkit injects the driver into pods that ask for it by annotation, and
  #    NRI_MANAGEMENT_CDI_DEVICE_NAMESPACES allows that for the agent's namespace.
  #  - RUNTIME_CONFIG_SOURCE=file: on GKE 1.33 and later the toolkit otherwise misconfigures containerd's
  #    config.toml and the Operator's own containers fail to start (NVIDIA's GKE guide).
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
        - name: RUNTIME_CONFIG_SOURCE
          value: file
        - name: NRI_MANAGEMENT_CDI_DEVICE_NAMESPACES
          value: ${kubernetes_namespace.cwagent.metadata[0].name}
  EOT

  # Final chart values, in increasing priority: common values, then the suite's values, then
  # var.helm_set_values (anything passed on the command line wins).
  helm_values = merge(
    {
      "clusterName"                = google_container_cluster.cwagent.name
      "region"                     = var.region
      "k8sMode"                    = "GKE"
      "roleArn"                    = aws_iam_role.cwagent.arn
      "applicationSignals.enabled" = "false"
      "containerInsights.enabled"  = "false"
      "containerLogs.enabled"      = "false"
    },
    local.suite_helm_values[var.test_dir],
    var.helm_set_values,
  )
}

data "external" "clone_helm_chart" {
  program = ["bash", "-c", <<-EOT
    set -e
    rm -rf ./helm-charts
    git clone -b ${var.helm_chart_branch} ${var.helm_chart_repo} ./helm-charts
    # The filters suite's OTLP tests (otlp_test.go) need the chart's OTLP endpoint. A chart without the
    # otlp values block (a release before it) still runs the Container Insights filter tests; the OTLP
    # ones skip (OTLP_ENDPOINT_IN_CHART), same check as terraform/eks/daemon/otel-filters/main.tf.
    otlp=true
    if ! grep -qE '^otlp:' ./helm-charts/charts/amazon-cloudwatch-observability/values.yaml; then
      echo "${var.helm_chart_branch} has no top-level otlp block in values.yaml: the OTLP filter tests will skip" >&2
      otlp=false
    fi
    echo "{\"status\":\"ready\",\"otlp\":\"$otlp\"}"
  EOT
  ]
}

resource "helm_release" "aws_observability" {
  name      = "amazon-cloudwatch-observability"
  chart     = "./helm-charts/charts/amazon-cloudwatch-observability"
  namespace = kubernetes_namespace.cwagent.metadata[0].name

  set = [for name, value in local.helm_values : { name = name, value = value }]

  # otelFilters and the vLLM/Knative solution flags are lists/nested maps, which --set can't express;
  # only the filters suite needs them.
  # Metric names are case-sensitive. The exclude drops DCGM_FI_DEV_SM_CLOCK, and the lowercase entry
  # must not drop DCGM_FI_DEV_GPU_TEMP.
  values = local.is_filters ? [local.filters_values_yaml] : local.is_gpu_operator ? [local.gpu_operator_chart_values_yaml] : local.is_gpu_filters ? [yamlencode({
    otelFilters = {
      namespaces  = { exclude = ["gpu-drop"] }
      metricNames = { exclude = ["DCGM_FI_DEV_SM_CLOCK", "dcgm_fi_dev_gpu_temp"] }
    }
  })] : []

  depends_on = [
    data.external.clone_helm_chart,
    aws_iam_role_policy_attachment.cwagent_server_policy,
  ]
}

# dcgm-exporter's own pods have real, kubelet-level startup races independent of CloudWatch metrics
# propagation (confirmed: run 49574948935, 2026-12-15 -- FailedMount "ConfigMap ... not registered"
# and NetworkNotReady events, 2-5 pod restarts before stabilizing, all self-healed by kubelet's own
# retry logic, no action needed from us). Waiting here for the pods to actually report Ready, instead
# of folding that variable startup time into the *_workload_ready resources' fixed propagation-delay
# sleep, means that sleep only has to cover the one thing it was sized for.
#
# Uses `kubectl rollout status` on the DaemonSet, not `kubectl wait` on pods matched by a label --
# `kubectl wait` only operates on whichever pods already exist at the instant it runs, so on the gpu
# suite (two GPU node pools, two expected dcgm-exporter pods) it reported success after confirming
# only the one pod that happened to exist already, never noticing the second pod didn't even exist
# yet (confirmed: run 49595674519, 2026-12-15 -- "pod/dcgm-exporter-z6vkz condition met" after 27s,
# while the other pod took 7+ minutes to even get created). `rollout status` instead tracks the
# DaemonSet's own desiredNumberScheduled/numberReady fields, which stay accurate regardless of when
# each pod actually gets created.
resource "null_resource" "dcgm_exporter_ready" {
  count = local.gpu_suite ? 1 : 0
  # Must wait for both GPU node pools to exist, not just the chart install -- without this, the
  # DaemonSet's own desiredNumberScheduled can still be artificially low (counting only whichever
  # nodes already existed at the moment this ran), so rollout status reports "done" correctly for
  # that stale count and this resource finishes seconds after being created, long before the actual
  # GPU nodes are even registered. Confirmed: run 49614009312, 2026-12-15 -- this resource completed
  # in 4s, a full 5 minutes before null_resource.nvidia_driver_installer even started, and the idle
  # node's DCGM metrics never showed up at all for the rest of that run.
  depends_on = [
    helm_release.aws_observability,
    google_container_node_pool.gpu_multi,
    google_container_node_pool.gpu_single,
    null_resource.nvidia_driver_installer,
  ]
  provisioner "local-exec" {
    command = <<-EOT
      DS=""
      for i in $(seq 1 30); do
        DS=$(${local.kubectl} get daemonset -l k8s-app=dcgm-exporter -o name 2>/dev/null)
        [ -n "$DS" ] && break
        sleep 10
      done
      if [ -z "$DS" ]; then
        echo "--- dcgm-exporter DaemonSet never appeared ---"
        exit 0
      fi
      ${local.kubectl} rollout status "$DS" --timeout=10m || {
        echo "--- dcgm-exporter pods never reached Ready ---"
        ${local.kubectl} get pods -l k8s-app=dcgm-exporter -o wide || true
        for p in $(${local.kubectl} get pods -l k8s-app=dcgm-exporter -o name); do
          echo "-- describe $p --"
          ${local.kubectl} describe "$p" || true
          echo "-- logs $p --"
          ${local.kubectl} logs "$p" --all-containers --tail=200 || true
        done
      }
    EOT
  }
}

#####################################################################
# attr_limit: 2 extra node pools. The cluster's own default pool (above) doubles as the "low" node;
# these two cover "mid" and "high" -- 3 single-node pools, same shape as EKS's 3 aws_eks_node_group
# resources (terraform/eks/daemon/otel-attr-limit/main.tf). None of the 3 set `labels` here -- see the
# cluster resource's own comment above for why (GKE's 1024-byte node_config.labels cap); all 3 get
# their sentinel/padding labels from null_resource.attr_limit_node_labels below instead, same
# end state as AKS's port, though AKS needed it for a different reason (no per-pool labels on AKS at
# all, vs. GKE's per-pool labels existing but being too small a field for this suite's label volume).
#####################################################################
resource "google_container_node_pool" "attr_limit_mid" {
  count   = local.is_attr_limit ? 1 : 0
  name    = "attr-limit-mid"
  cluster = google_container_cluster.cwagent.name
  # Must match the (regional) cluster's own location; node_locations pins the actual node to one zone.
  location       = local.gcp_region
  node_locations = [var.gcp_zone]
  node_count     = 1

  node_config {
    machine_type = var.gke_node_machine_type
    disk_size_gb = 50
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }
}

resource "google_container_node_pool" "attr_limit_high" {
  count   = local.is_attr_limit ? 1 : 0
  name    = "attr-limit-high"
  cluster = google_container_cluster.cwagent.name
  # Must match the (regional) cluster's own location; node_locations pins the actual node to one zone.
  location       = local.gcp_region
  node_locations = [var.gcp_zone]
  node_count     = 1

  node_config {
    machine_type = var.gke_node_machine_type
    disk_size_gb = 50
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }
}

# Applies each tier's sentinel/padding labels directly to the Node objects via kubectl, after they
# exist -- the Kubernetes API has no byte cap on label size (only GKE's node-pool-create API does).
# cloud.google.com/gke-nodepool is GKE's own built-in label (always present, not something this
# module sets) naming which pool a node belongs to, so each tier's node is found precisely by its
# pool name, unlike AKS's port, which has no such label to select on and has to sort node names and
# guess instead.
resource "null_resource" "attr_limit_node_labels" {
  count = local.is_attr_limit ? 1 : 0
  depends_on = [
    google_container_cluster.cwagent,
    google_container_node_pool.attr_limit_mid,
    google_container_node_pool.attr_limit_high,
  ]
  provisioner "local-exec" {
    command = <<-EOT
      set -e
      KC='${local_sensitive_file.kubeconfig.filename}'
      label_pool() {
        pool="$1"; shift
        node=""
        for i in $(seq 1 30); do
          node=$(kubectl --kubeconfig="$KC" get nodes -l "cloud.google.com/gke-nodepool=$pool" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)
          [ -n "$node" ] && break
          sleep 10
        done
        if [ -z "$node" ]; then
          echo "no Ready node found for pool $pool after 5 minutes" >&2
          exit 1
        fi
        kubectl --kubeconfig="$KC" label --overwrite node "$node" "$@"
      }
      label_pool "default-pool" ${join(" ", [for k, v in local.al_labels["low"] : "'${k}=${v}'"])}
      label_pool "attr-limit-mid" ${join(" ", [for k, v in local.al_labels["mid"] : "'${k}=${v}'"])}
      label_pool "attr-limit-high" ${join(" ", [for k, v in local.al_labels["high"] : "'${k}=${v}'"])}
    EOT
  }
}

#####################################################################
# Point the chart's agent at the image under test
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
      # The chart also runs a cluster-scraper agent when OTel Container Insights is on; without this it would
      # keep the chart's default image and not test the build under test.
      %{~if lookup(local.helm_values, "otelContainerInsights.enabled", "false") == "true"~}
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
    EOT
  }
}

#####################################################################
# Load generator: pushes OTLP to localhost:4318 for 3 min via hostNetwork
#####################################################################
# See otlp_load_generator.sh for what the payloads carry and why.
resource "kubernetes_job_v1" "otlp_load" {
  count = (local.is_standard || local.is_filters || local.is_attr_limit || local.gpu_suite || local.is_gpu_managed || local.is_gpu_operator) ? 0 : 1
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
            prefix           = "gke"
            service_name     = local.load_gen_service_name
            instance_id      = google_container_cluster.cwagent.name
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
# Test workloads for the standard suite. They copy terraform/eks/daemon/otel (and the AKS standard
# suite), so the kube-state-metrics workload metrics (statefulset, job, cronjob, replicaset,
# deployment) have data and the tests have known workloads to compare against. They land on the
# default pool, which carries the node-color=blue label in this suite.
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
  depends_on = [google_container_cluster.cwagent]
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
  depends_on = [google_container_cluster.cwagent]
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
  depends_on = [google_container_cluster.cwagent]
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
  depends_on = [google_container_cluster.cwagent]
}

# The kubernetes provider has no ReplicaSet resource, so apply one with kubectl.
resource "null_resource" "ksm_replicaset" {
  count      = local.is_standard ? 1 : 0
  depends_on = [google_container_cluster.cwagent, local_sensitive_file.kubeconfig]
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

# Waits for the workloads, then 240 s for metrics to reach CloudWatch, as the EKS and AKS stacks do
# before go test. A workload that is not ready does not stop the apply, so diagnostics and test
# results still appear.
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
      sleep 240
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
# Test workloads for the filters suite. Copies terraform/eks/daemon/otel-filters/main.tf (EKS): one
# "filters-e2e" Deployment per namespace (2 replicas, one per node, logger + otlp-sender containers),
# plus vLLM/Knative stand-in inference servers in 2 of those namespaces, plus a host-log DaemonSet in
# its own (excluded) namespace.
#####################################################################
resource "kubernetes_namespace" "filters" {
  for_each = local.is_filters ? toset(local.filters_namespaces) : toset([])
  metadata {
    name = each.key
  }
  depends_on = [google_container_cluster.cwagent]
}

resource "kubernetes_config_map_v1" "filters_sender" {
  for_each = local.is_filters ? toset(local.filters_namespaces) : toset([])
  metadata {
    name      = "otlp-e2e-sender"
    namespace = kubernetes_namespace.filters[each.key].metadata[0].name
  }
  data = {
    "sender.sh" = file("${path.module}/../../otlp_service_sender.sh")
  }
}

resource "kubernetes_deployment_v1" "filters_e2e" {
  for_each = local.is_filters ? toset(local.filters_namespaces) : toset([])
  metadata {
    name      = "filters-e2e"
    namespace = kubernetes_namespace.filters[each.key].metadata[0].name
  }
  spec {
    replicas = 2
    selector { match_labels = { app = "filters-e2e" } }
    template {
      metadata {
        labels = {
          "app"                            = "filters-e2e"
          "filters-e2e-keep-a"             = "v"
          "filters-e2e-keep-secret"        = "v"
          "filters-e2e-other"              = "v"
          "filters-e2e.example.com/keep-x" = "v"
          "filters-e2e-keep-secret-x"      = "v"
          "app-extra"                      = "v"
        }
      }
      spec {
        affinity {
          pod_anti_affinity {
            required_during_scheduling_ignored_during_execution {
              label_selector {
                match_labels = { app = "filters-e2e" }
              }
              topology_key = "kubernetes.io/hostname"
            }
          }
        }
        container {
          name    = "logger"
          image   = "busybox:1.36"
          command = ["sh", "-c", "while true; do echo otel-filters-e2e ${each.key}; sleep 5; done"]
          resources {
            requests = { cpu = "10m", memory = "16Mi" }
          }
        }
        container {
          name    = "otlp-sender"
          image   = "curlimages/curl:8.8.0"
          command = ["sh", "/sender/sender.sh"]
          env {
            name  = "OTLP_CASE"
            value = each.key
          }
          env {
            name  = "OTLP_METRICS"
            value = "otlp_e2e_requests otlp_e2e_unlisted"
          }
          resources {
            requests = { cpu = "10m", memory = "16Mi" }
          }
          volume_mount {
            name       = "sender"
            mount_path = "/sender"
          }
        }
        volume {
          name = "sender"
          config_map {
            name = kubernetes_config_map_v1.filters_sender[each.key].metadata[0].name
          }
        }
      }
    }
  }
}

resource "kubernetes_config_map_v1" "filters_inference" {
  for_each = local.is_filters ? toset(local.filters_inference_namespaces) : toset([])
  metadata {
    name      = "filters-e2e-inference"
    namespace = kubernetes_namespace.filters[each.key].metadata[0].name
  }
  data = {
    "vllm.conf"       = <<-EOT
      events {}
      http {
        access_log off;
        default_type "text/plain; version=0.0.4";
        server {
          listen 8080;
          root /stub/vllm;
        }
      }
    EOT
    "knative.conf"    = <<-EOT
      events {}
      http {
        access_log off;
        default_type "text/plain; version=0.0.4";
        server {
          listen 9091;
          root /stub/knative;
        }
      }
    EOT
    "vllm-metrics"    = <<-EOT
      # HELP vllm:num_requests_running Number of requests in model execution batches.
      # TYPE vllm:num_requests_running gauge
      vllm:num_requests_running{model_name="filters-e2e"} 1
    EOT
    "knative-metrics" = <<-EOT
      # HELP revision_request_count The number of requests that are routed to queue-proxy.
      # TYPE revision_request_count counter
      revision_request_count{response_code="200"} 1
    EOT
  }
}

resource "kubernetes_deployment_v1" "filters_e2e_inference" {
  for_each = local.is_filters ? toset(local.filters_inference_namespaces) : toset([])
  metadata {
    name      = "filters-e2e-inference"
    namespace = kubernetes_namespace.filters[each.key].metadata[0].name
  }
  spec {
    replicas = 2
    selector { match_labels = { app = "filters-e2e-inference" } }
    template {
      metadata {
        labels = {
          "app"                                = "filters-e2e-inference"
          "component"                          = "predictor"
          "serving.kserve.io/inferenceservice" = "filters-e2e"
          "serving.knative.dev/revision"       = "filters-e2e-00001"
        }
      }
      spec {
        affinity {
          pod_anti_affinity {
            required_during_scheduling_ignored_during_execution {
              label_selector {
                match_labels = { app = "filters-e2e-inference" }
              }
              topology_key = "kubernetes.io/hostname"
            }
          }
        }
        container {
          name    = "kserve-container"
          image   = "nginx:1.27-alpine"
          command = ["nginx", "-c", "/stub/vllm.conf", "-g", "daemon off;"]
          port {
            container_port = 8080
          }
          resources {
            requests = { cpu = "10m", memory = "16Mi" }
          }
          volume_mount {
            name       = "stub"
            mount_path = "/stub"
          }
        }
        container {
          name    = "queue-proxy"
          image   = "nginx:1.27-alpine"
          command = ["nginx", "-c", "/stub/knative.conf", "-g", "daemon off;"]
          port {
            name           = "http-usermetric"
            container_port = 9091
          }
          resources {
            requests = { cpu = "10m", memory = "16Mi" }
          }
          volume_mount {
            name       = "stub"
            mount_path = "/stub"
          }
        }
        volume {
          name = "stub"
          config_map {
            name = kubernetes_config_map_v1.filters_inference[each.key].metadata[0].name
            items {
              key  = "vllm.conf"
              path = "vllm.conf"
            }
            items {
              key  = "knative.conf"
              path = "knative.conf"
            }
            items {
              key  = "vllm-metrics"
              path = "vllm/metrics"
            }
            items {
              key  = "knative-metrics"
              path = "knative/metrics"
            }
          }
        }
      }
    }
  }
}

# Host log writer: a marker line in /var/log/messages on every node. The namespace is not in
# filters_namespaces, so its own metrics and logs are dropped by the namespaces filter.
resource "kubernetes_namespace" "filters_host" {
  count = local.is_filters ? 1 : 0
  metadata {
    name = "filters-host"
  }
  depends_on = [google_container_cluster.cwagent]
}

resource "kubernetes_daemon_set_v1" "filters_host_log_writer" {
  count = local.is_filters ? 1 : 0
  metadata {
    name      = "filters-e2e-host"
    namespace = kubernetes_namespace.filters_host[0].metadata[0].name
  }
  spec {
    selector {
      match_labels = { app = "filters-e2e-host" }
    }
    template {
      metadata {
        labels = { app = "filters-e2e-host" }
      }
      spec {
        container {
          name    = "writer"
          image   = "busybox:1.36"
          command = ["sh", "-c", "while true; do echo otel-filters-e2e host >> /host/messages; sleep 5; done"]
          resources {
            requests = { cpu = "10m", memory = "16Mi" }
          }
          volume_mount {
            name       = "messages"
            mount_path = "/host/messages"
          }
        }
        volume {
          name = "messages"
          host_path {
            path = "/var/log/messages"
            type = "FileOrCreate"
          }
        }
      }
    }
  }
}

resource "null_resource" "filters_workload_ready" {
  count = local.is_filters ? 1 : 0
  depends_on = [
    null_resource.restart_pods,
    kubernetes_deployment_v1.filters_e2e,
    kubernetes_deployment_v1.filters_e2e_inference,
    kubernetes_daemon_set_v1.filters_host_log_writer,
  ]
  provisioner "local-exec" {
    command = <<-EOT
      echo "Waiting 3 minutes for metrics and logs to propagate..."
      sleep 180
    EOT
  }
}

#####################################################################
# gpu_filters and gpu: the shared multi-GPU node pool, manually-managed NVIDIA
# driver + device plugin, and (gpu only) the idle single-GPU node pool.
# Mirrors terraform/eks/daemon/otel-gpu-filters's and otel-gpu's gpu_multi /
# gpu_single node groups.
#####################################################################
resource "google_container_node_pool" "gpu_multi" {
  count      = local.gpu_suite ? 1 : 0
  name       = "gpu-multi"
  cluster    = google_container_cluster.cwagent.name
  location   = google_container_cluster.cwagent.location
  node_count = 1

  node_config {
    machine_type = var.gke_gpu_machine_type
    disk_size_gb = 100
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]

    # local.gke_driver_version's own comment covers why this is uniform across suites: staying on
    # INSTALLATION_DISABLED keeps the chart's own device-plugin/dcgm-exporter in the test path for every
    # GPU suite instead of GKE's bundled equivalents.
    guest_accelerator {
      type  = var.gke_gpu_accelerator_type
      count = var.gke_gpu_accelerator_count
      gpu_driver_installation_config {
        gpu_driver_version = local.gke_driver_version
      }
    }

    labels = merge(
      {
        "ci-test.example.com/multi-gpu"           = "true"
        "gke-no-default-nvidia-gpu-device-plugin" = "true"
        # The community device-plugin chart's default affinity (and the DRA driver chart's
        # kubeletPlugin affinity) requires one of a few node labels before it schedules at all --
        # Node Feature Discovery labels we don't run, or this one. Confirmed the hard way: run
        # 49281168175 (2026-12-14) showed the device-plugin pod never scheduled at all without it
        # ("0/2 nodes are available: 1 Insufficient nvidia.com/gpu"). EKS's own node groups set this
        # unconditionally for the same reason.
        "nvidia.com/gpu.present" = "true"
      },
      (local.is_gpu || local.is_gpu_dra) ? { "ci-test.example.com/node-color" = "green" } : {},
    )
  }
}

# gpu only: the idle node that contrasts host.type against gpu_multi above.
resource "google_container_node_pool" "gpu_single" {
  count      = local.is_gpu ? 1 : 0
  name       = "gpu-single"
  cluster    = google_container_cluster.cwagent.name
  location   = google_container_cluster.cwagent.location
  node_count = 1

  node_config {
    machine_type = var.gke_gpu_single_machine_type
    disk_size_gb = 100
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]

    guest_accelerator {
      type  = var.gke_gpu_accelerator_type
      count = 1
      gpu_driver_installation_config {
        # See local.gke_driver_version's own comment -- uniform across suites.
        gpu_driver_version = local.gke_driver_version
      }
    }

    labels = {
      "ci-test.example.com/node-color"          = "green"
      "gke-no-default-nvidia-gpu-device-plugin" = "true"
      "nvidia.com/gpu.present"                  = "true"
    }
  }
}

# Runs GKE's real driver-installation tool, cos-gpu-installer, directly ourselves, bypassing GKE's own
# bundled device-plugin pod that normally gates it on gke-no-default-nvidia-gpu-device-plugin being
# unset. Confirmed the hard way in a live debug cluster: that bundled pod skips the install entirely
# once the label is set (it suppresses driver-install and device-plugin together, not just the
# device-plugin), and the older GoogleCloudPlatform/container-engine-accelerators installer this
# replaced never reliably reached the host's real driver path. cos-gpu-installer, GKE's own tool
# (image cos-nvidia-installer:fixed, pre-cached on every COS node), installs correctly when invoked
# directly: confirmed real kernel modules loaded and libnvidia-ml.so landed at
# /home/kubernetes/bin/nvidia/lib64 via the same bind-mount convention GKE's own bundle uses
# (kubernetes-bin volume: host /home/kubernetes/bin at container path /usr/local).
resource "null_resource" "nvidia_driver_installer" {
  count      = local.gpu_suite ? 1 : 0
  depends_on = [google_container_node_pool.gpu_multi, google_container_node_pool.gpu_single, local_sensitive_file.kubeconfig]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' apply -f -
      apiVersion: apps/v1
      kind: DaemonSet
      metadata:
        name: nvidia-driver-installer
        namespace: kube-system
      spec:
        selector:
          matchLabels:
            app: nvidia-driver-installer
        template:
          metadata:
            labels:
              app: nvidia-driver-installer
          spec:
            nodeSelector:
              nvidia.com/gpu.present: "true"
            tolerations:
            - key: nvidia.com/gpu
              operator: Exists
              effect: NoSchedule
            hostPID: true
            containers:
            - name: nvidia-driver-installer
              image: cos-nvidia-installer:fixed
              # readinessProbe below is what actually gates rollout status below on install completion
              # (success or failure) -- without it, Kubernetes marks the container Ready as soon as the
              # shell starts, not once /cos-gpu-installer finishes.
              command: ["sh", "-c", "/cos-gpu-installer install; touch /tmp/install-done; sleep infinity"]
              securityContext:
                privileged: true
              readinessProbe:
                exec:
                  command: ["test", "-f", "/tmp/install-done"]
                periodSeconds: 5
                failureThreshold: 120
              env:
              - name: NVIDIA_INSTALL_DIR_HOST
                value: /home/kubernetes/bin/nvidia
              - name: NVIDIA_INSTALL_DIR_CONTAINER
                value: /usr/local/nvidia
              - name: VULKAN_ICD_DIR_HOST
                value: /home/kubernetes/bin/nvidia/vulkan/icd.d
              - name: VULKAN_ICD_DIR_CONTAINER
                value: /etc/vulkan/icd.d
              - name: ROOT_MOUNT_DIR
                value: /root
              - name: COS_TOOLS_DIR_HOST
                value: /var/lib/cos-tools
              - name: COS_TOOLS_DIR_CONTAINER
                value: /build/cos-tools
              volumeMounts:
              - name: dev
                mountPath: /dev
              - name: nvidia-config
                mountPath: /etc/nvidia
              - name: vulkan-icd-mount
                mountPath: /etc/vulkan/icd.d
              - name: root-mount
                mountPath: /root
              - name: kubernetes-bin
                mountPath: /usr/local
              - name: cos-tools
                mountPath: /build/cos-tools
            volumes:
            - name: dev
              hostPath:
                path: /dev
            - name: nvidia-config
              hostPath:
                path: /etc/nvidia
                type: DirectoryOrCreate
            - name: vulkan-icd-mount
              hostPath:
                path: /home/kubernetes/bin/nvidia/vulkan/icd.d
                type: DirectoryOrCreate
            - name: root-mount
              hostPath:
                path: /
                type: Directory
            - name: kubernetes-bin
              hostPath:
                path: /home/kubernetes/bin
                type: Directory
            - name: cos-tools
              hostPath:
                path: /var/lib/cos-tools
                type: DirectoryOrCreate
      EOF
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system rollout status daemonset/nvidia-driver-installer --timeout=10m
    EOT
  }
}

#####################################################################
# Test workloads for the attr_limit suite. Copies terraform/eks/daemon/otel-attr-limit/main.tf (EKS):
# one nginx Deployment per node tier, pinned to that tier's node via node_selector.
#####################################################################
resource "kubernetes_deployment_v1" "attr_limit_nginx" {
  for_each = local.is_attr_limit ? toset(["low", "mid", "high"]) : toset([])
  metadata {
    name      = "attr-limit-nginx-${each.key}"
    namespace = "default"
  }
  spec {
    replicas = 1
    selector { match_labels = { app = "attr-limit-nginx-${each.key}" } }
    template {
      metadata {
        labels = merge({ app = "attr-limit-nginx-${each.key}" }, local.al_extra_pod_labels[each.key])
      }
      spec {
        node_selector = { "ci-test.example.com/attr-limit-node" = "node-${each.key}" }
        container {
          name  = "nginx"
          image = "public.ecr.aws/nginx/nginx:latest"
          port { container_port = 80 }
        }
      }
    }
  }
  depends_on = [
    google_container_cluster.cwagent,
    google_container_node_pool.attr_limit_mid,
    google_container_node_pool.attr_limit_high,
    # The "ci-test.example.com/attr-limit-node" label each pod's node_selector matches on is applied by
    # this resource, not node_config -- the pod can't schedule until it has run.
    null_resource.attr_limit_node_labels,
  ]
}

resource "null_resource" "attr_limit_workload_ready" {
  count      = local.is_attr_limit ? 1 : 0
  depends_on = [null_resource.restart_pods, kubernetes_deployment_v1.attr_limit_nginx]
  provisioner "local-exec" {
    command = <<-EOT
      echo "Waiting 3 minutes for metrics to propagate..."
      sleep 180
    EOT
  }
}

resource "helm_release" "nvidia_device_plugin" {
  count      = local.needs_device_plugin ? 1 : 0
  name       = "nvidia-device-plugin"
  repository = "https://nvidia.github.io/k8s-device-plugin"
  chart      = "nvidia-device-plugin"
  namespace  = "kube-system"
  # Same reason as helm_release.nvidia_dra_driver's own wait=false: a stuck pod (ContainerCreating,
  # ERROR_LIBRARY_NOT_FOUND, etc.) fails the whole apply here with a generic "context deadline exceeded"
  # at Helm's 5-minute default, before any gpu-burn pod gets created at all -- confirmed: run
  # 49364779669 (2026-12-14), gpu suite, 2 nodes to match. wait=false lets apply continue to the
  # gpu-burn/multi-gpu-burn resources' own 10-minute diagnostics instead.
  wait = false

  set = [
    { name = "tolerations[0].key", value = "nvidia.com/gpu" },
    { name = "tolerations[0].operator", value = "Exists" },
    { name = "tolerations[0].effect", value = "NoSchedule" },
    # Points the chart at the real path null_resource.nvidia_driver_installer's cos-gpu-installer
    # writes to (confirmed in a live debug cluster -- see that resource's own comment).
    { name = "nvidiaDriverRoot", value = "/home/kubernetes/bin/nvidia" },
    # The chart's default container security context drops all capabilities and relies on the NVIDIA
    # Container Toolkit + CDI to grant device access declaratively -- but cos-gpu-installer only
    # installs the kernel driver and bare NVML userspace libs, not the full container toolkit, so CDI is
    # unconfigured here. Without this, NVML fails with a generic "Unknown Error" even with the driver
    # genuinely installed and /dev/nvidia* genuinely present (confirmed in the live debug cluster).
    { name = "securityContext.privileged", value = "true" },
  ]

  depends_on = [google_container_node_pool.gpu_multi, google_container_node_pool.gpu_single, null_resource.nvidia_driver_installer]
}

# gpu only: one Deployment on the multi-GPU node, holding 1 of its 2 GPUs. The other 1 stays unused,
# and the idle single-GPU node never gets a workload -- see dcgm_test.go/multi_gpu_test.go's
# idle-vs-active and host.type checks.
#
# The container needs the same driver-root visibility fix as helm_release.nvidia_device_plugin's own
# nvidiaDriverRoot -- without it, the container's own dynamic linker can't find libcuda.so.1 at all
# (confirmed the hard way on a hand-rolled debug cluster, 2026-12-16: deployment rolled out and stayed
# Running, process attached to the GPU per nvidia-smi, DCGM even reports correlated series for it, but
# the actual gpu_burn binary crashed at exec time on the missing library -- genuinely zero utilization
# forever, not a timing issue). DCGM's own pod/container correlation only reflects which cgroup a GPU
# device node is assigned to, not whether the process using it ever successfully initializes CUDA, so
# every *correlation*-style check (TestMultiGPUCorrelatedCount, TestDCGMGpuburnContainerName, etc.)
# passes regardless -- only a genuine utilization check like TestDCGMActiveNodeNonzero catches this.
resource "null_resource" "multi_gpu_burn" {
  count      = local.is_gpu ? 1 : 0
  depends_on = [helm_release.nvidia_device_plugin]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' apply -f -
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: multi-gpu-burn
        namespace: default
      spec:
        replicas: 1
        selector:
          matchLabels:
            app: multi-gpu-burn
        template:
          metadata:
            labels:
              app: multi-gpu-burn
              ci-test.example.com/pod-color: magenta
          spec:
            tolerations:
            - key: nvidia.com/gpu
              operator: Exists
              effect: NoSchedule
            nodeSelector:
              ci-test.example.com/multi-gpu: "true"
            containers:
            - name: gpu-burn
              image: chrstnhntschl/gpu_burn:latest
              args: ["3600"]
              env:
              - name: LD_LIBRARY_PATH
                value: /usr/local/nvidia/lib64:/lib/x86_64-linux-gnu
              securityContext:
                privileged: true
              resources:
                limits:
                  nvidia.com/gpu: "1"
              volumeMounts:
              - name: nvidia-driver-root
                mountPath: /usr/local/nvidia
                readOnly: true
            volumes:
            - name: nvidia-driver-root
              hostPath:
                path: /home/kubernetes/bin/nvidia
      EOF
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default rollout status deployment/multi-gpu-burn --timeout=10m || {
        echo "--- node allocatable ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}'
        echo "--- multi-gpu-burn pod events ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default describe pods -l app=multi-gpu-burn
        echo "--- multi-gpu-burn container logs ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default logs -l app=multi-gpu-burn --all-containers --tail=200 || true
        echo "--- kube-system nvidia-related pods ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system get pods -o wide | grep -i nvidia || true
        echo "--- kube-system nvidia-related pod events ---"
        for p in $(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system get pods -o name | grep -i nvidia); do
          echo "-- $p --"
          kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system describe "$p" || true
        done
        echo "--- kube-system nvidia-related pod logs ---"
        for p in $(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system get pods -o name | grep -i nvidia); do
          echo "-- $p --"
          kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system logs "$p" --all-containers --tail=200 || true
        done
        exit 1
      }
      # Rollout success only means the pod reached Ready -- it says nothing about whether the
      # gpu-burn process inside is actually driving GPU load (confirmed the hard way: run
      # 49647248769, 2026-12-15 -- rollout succeeded, pod stayed Running, but DCGM_FI_DEV_GPU_UTIL
      # read a genuine 0 for the pod's whole lifetime per CloudWatch). Capture its own stdout and an
      # independent nvidia-smi reading unconditionally, not just on rollout failure, so the next
      # occurrence has direct evidence instead of requiring a CloudWatch lookup after the fact.
      echo "--- multi-gpu-burn container logs (unconditional) ---"
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default logs -l app=multi-gpu-burn --tail=50 || true
      echo "--- multi-gpu-burn nvidia-smi (unconditional) ---"
      POD=$(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default get pods -l app=multi-gpu-burn -o jsonpath='{.items[0].metadata.name}')
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default exec "$POD" -- nvidia-smi || true
    EOT
  }
}

# gpu only: no agent runs, and no test queries, before DCGM has had time to report the single-GPU
# node's idle series alongside the multi-GPU node's, and metrics have propagated to CloudWatch (same
# 6-minute wait as terraform/eks/daemon/otel-gpu's validator).
resource "null_resource" "gpu_workload_ready" {
  count      = local.is_gpu ? 1 : 0
  depends_on = [null_resource.restart_pods, null_resource.multi_gpu_burn, null_resource.dcgm_exporter_ready]
  provisioner "local-exec" {
    command = "sleep 360"
  }
}

# Same driver-root visibility fix as null_resource.multi_gpu_burn's own container -- see that
# resource's comment.
resource "null_resource" "gpu_burn" {
  for_each   = toset(local.gpu_burn_namespaces)
  depends_on = [helm_release.nvidia_device_plugin]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' apply -f -
      apiVersion: v1
      kind: Namespace
      metadata:
        name: ${each.key}
      ---
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: gpu-burn
        namespace: ${each.key}
      spec:
        replicas: 1
        selector:
          matchLabels:
            app: gpu-burn
        template:
          metadata:
            labels:
              app: gpu-burn
          spec:
            tolerations:
            - key: nvidia.com/gpu
              operator: Exists
              effect: NoSchedule
            nodeSelector:
              ci-test.example.com/multi-gpu: "true"
            containers:
            - name: gpu-burn
              image: chrstnhntschl/gpu_burn:latest
              args: ["3600"]
              env:
              - name: LD_LIBRARY_PATH
                value: /usr/local/nvidia/lib64:/lib/x86_64-linux-gnu
              securityContext:
                privileged: true
              resources:
                limits:
                  nvidia.com/gpu: "1"
              volumeMounts:
              - name: nvidia-driver-root
                mountPath: /usr/local/nvidia
                readOnly: true
            volumes:
            - name: nvidia-driver-root
              hostPath:
                path: /home/kubernetes/bin/nvidia
      EOF
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n ${each.key} rollout status deployment/gpu-burn --timeout=10m || {
        echo "--- node allocatable ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}'
        echo "--- gpu-burn pod events (${each.key}) ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n ${each.key} describe pods -l app=gpu-burn
        echo "--- gpu-burn container logs (${each.key}) ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n ${each.key} logs -l app=gpu-burn --all-containers --tail=200 || true
        echo "--- kube-system nvidia-related pods ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system get pods -o wide | grep -i nvidia || true
        echo "--- kube-system nvidia-related pod events ---"
        for p in $(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system get pods -o name | grep -i nvidia); do
          echo "-- $p --"
          kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system describe "$p" || true
        done
        echo "--- kube-system nvidia-related pod logs ---"
        for p in $(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system get pods -o name | grep -i nvidia); do
          echo "-- $p --"
          kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system logs "$p" --all-containers --tail=200 || true
        done
        exit 1
      }
    EOT
  }
}

# No agent runs before both gpu-burn pods hold their GPUs. Otherwise a GPU exports series without a pod
# before its pod starts, and they look the same as the stripped gpu-drop GPU (see gpu_filters_test.go).
resource "null_resource" "gpu_filters_workload_ready" {
  count      = local.is_gpu_filters ? 1 : 0
  depends_on = [null_resource.restart_pods, null_resource.gpu_burn, null_resource.dcgm_exporter_ready]
  provisioner "local-exec" {
    command = "sleep 240"
  }
}

#####################################################################
# gpu_dra: the NVIDIA DRA driver chart, replacing the device plugin, and a burn workload that claims 1
# of the multi-GPU node's 2 GPUs via a ResourceClaimTemplate instead of the nvidia.com/gpu device-plugin
# resource. Mirrors terraform/eks/daemon/otel-gpu-dra, with the same chart flags.
#####################################################################
resource "helm_release" "nvidia_dra_driver" {
  count            = local.is_gpu_dra ? 1 : 0
  depends_on       = [google_container_node_pool.gpu_multi, null_resource.nvidia_driver_installer]
  name             = "nvidia-dra-driver-gpu"
  repository       = var.nvidia_dra_repo
  chart            = "nvidia-dra-driver-gpu"
  namespace        = "nvidia-dra-driver-gpu"
  create_namespace = true
  version          = var.nvidia_dra_chart_version != "" ? var.nvidia_dra_chart_version : null
  # Same reason as helm_release.aws_observability: if the kubeletPlugin DaemonSet doesn't reach Ready in
  # time, wait=true (Helm's default) fails the whole apply with a generic "context deadline exceeded"
  # and no pod-level detail (confirmed: run 49354033653, 2026-12-14). wait=false lets apply continue to
  # null_resource.gpu_burn_dra's own diagnostics, which dump the actual pod logs on failure.
  wait = false

  set = [
    { name = "gpuResourcesEnabledOverride", value = "true" },
    { name = "resources.gpus.enabled", value = "true" },
    { name = "resources.computeDomains.enabled", value = "false" },
    # nodeSelector map values must be strings; type=string stops the provider coercing "true" to a bool
    # (which fails DaemonSet unmarshalling).
    { name = "kubeletPlugin.nodeSelector.ci-test\\.example\\.com/multi-gpu", value = "true", type = "string" },
    # EKS's gpu_dra node group runs untainted (no other workload needs protecting from it, so EKS adds
    # no taint at all) -- the chart's kubeletPlugin has no default toleration because of that. GKE
    # auto-taints every GPU node (nvidia.com/gpu=present:NoSchedule) regardless of what we declare, so
    # without this the kubeletPlugin DaemonSet matches zero nodes and deploys no pods at all. Confirmed
    # the hard way: run 49346476559 (2026-12-14) showed "No resources found in nvidia-dra-driver-gpu
    # namespace" after a suspiciously fast 5s helm install -- Helm's --wait considered a 0-desired
    # DaemonSet already satisfied.
    { name = "kubeletPlugin.tolerations[0].key", value = "nvidia.com/gpu" },
    { name = "kubeletPlugin.tolerations[0].operator", value = "Exists" },
    { name = "kubeletPlugin.tolerations[0].effect", value = "NoSchedule" },
    # The chart's default kubeletPlugin pod template requests a system-critical PriorityClass
    # (system-node-critical/system-cluster-critical). GKE restricts those to kube-system via a resource
    # quota scope; this chart installs into its own namespace (nvidia-dra-driver-gpu), same as EKS's own
    # terraform does, so this is a GKE-side quota restriction, not something wrong in the port. Without
    # this override: "Error creating: insufficient quota to match these scopes" from the
    # daemonset-controller itself, 0 pods ever created (run 49371391594, 2026-12-14).
    { name = "kubeletPlugin.priorityClassName", value = "" },
    # Same fix, same reason as helm_release.nvidia_device_plugin's own nvidiaDriverRoot -- see that
    # one's comment. /usr/local/nvidia is only the container-side bind-mount path cos-gpu-installer
    # itself sees; the real host path every consumer (device-plugin and this chart alike) needs to
    # point at is /home/kubernetes/bin/nvidia.
    { name = "nvidiaDriverRoot", value = "/home/kubernetes/bin/nvidia" },
  ]
}

# kubeletPlugin has the same underlying NVML dependency as helm_release.nvidia_device_plugin's
# container, so it likely needs the same /dev mount + privileged securityContext fix -- not yet
# confirmed against this chart's own DaemonSet template, which may expose these differently (or not at
# all) from the community device-plugin chart. Re-check before relying on gpu_dra passing.

resource "null_resource" "gpu_burn_dra" {
  count      = local.is_gpu_dra ? 1 : 0
  depends_on = [helm_release.nvidia_dra_driver]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' apply -f -
      apiVersion: resource.k8s.io/v1
      kind: ResourceClaimTemplate
      metadata:
        name: gpu-1
        namespace: default
      spec:
        spec:
          devices:
            requests:
            - name: gpu
              exactly:
                deviceClassName: gpu.nvidia.com
                count: 1
      ---
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: gpu-burn-dra
        namespace: default
      spec:
        replicas: 1
        revisionHistoryLimit: 2
        progressDeadlineSeconds: 300
        selector:
          matchLabels:
            app: gpu-burn-dra
        template:
          metadata:
            labels:
              app: gpu-burn-dra
              ci-test.example.com/pod-color: magenta
          spec:
            tolerations:
            - key: nvidia.com/gpu
              operator: Exists
              effect: NoSchedule
            nodeSelector:
              ci-test.example.com/multi-gpu: "true"
            resourceClaims:
            - name: gpu
              resourceClaimTemplateName: gpu-1
            containers:
            - name: gpu-burn
              image: chrstnhntschl/gpu_burn:latest
              args: ["3600"]
              resources:
                claims:
                - name: gpu
      EOF
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default rollout status deployment/gpu-burn-dra --timeout=10m || {
        echo "--- DeviceClass / ResourceSlice ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' get deviceclass,resourceslice -o wide
        echo "--- gpu-burn-dra pod events ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default describe pods -l app=gpu-burn-dra
        echo "--- gpu-burn-dra container logs ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default logs -l app=gpu-burn-dra --all-containers --tail=200 || true
        echo "--- DRA driver daemonsets (desired/current/ready reveal affinity/toleration mismatches even with 0 pods) ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n nvidia-dra-driver-gpu get daemonsets -o wide
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n nvidia-dra-driver-gpu describe daemonsets || true
        echo "--- DRA driver pods ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n nvidia-dra-driver-gpu get pods -o wide
        echo "--- DRA driver pod events ---"
        for p in $(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n nvidia-dra-driver-gpu get pods -o name); do
          echo "-- $p --"
          kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n nvidia-dra-driver-gpu describe "$p" || true
        done
        echo "--- DRA driver pod logs ---"
        for p in $(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n nvidia-dra-driver-gpu get pods -o name); do
          echo "-- $p --"
          kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n nvidia-dra-driver-gpu logs "$p" --all-containers --tail=200 || true
        done
        exit 1
      }
    EOT
  }
}

# No agent runs, and no test queries, before DCGM has correlated the claimed GPU to gpu-burn-dra and
# metrics have propagated to CloudWatch (same 6-minute wait as terraform/eks/daemon/otel-gpu-dra's
# validator).
resource "null_resource" "gpu_dra_workload_ready" {
  count      = local.is_gpu_dra ? 1 : 0
  depends_on = [null_resource.restart_pods, null_resource.gpu_burn_dra, null_resource.dcgm_exporter_ready]
  provisioner "local-exec" {
    command = "sleep 360"
  }
}

#####################################################################
# gpu_managed: GKE's own auto-managed driver path (gpu-driver-version=default), as opposed to the
# three suites above, which all self-install the driver via cos-gpu-installer and run our own
# chart's device-plugin/dcgm-exporter. This suite deliberately uses none of that -- GKE's own
# bundled device plugin and managed dcgm-exporter (namespace gke-managed-system) do the whole job,
# and the chart's existing prometheus/cw_k8s_ci_v0_dcgm_gke_managed scrape receiver (gated only on
# k8sMode: GKE, not suite-specific) already knows how to reach it.
#####################################################################
resource "google_container_node_pool" "gpu_managed" {
  count      = local.is_gpu_managed ? 1 : 0
  name       = "gpu-managed"
  cluster    = google_container_cluster.cwagent.name
  location   = google_container_cluster.cwagent.location
  node_count = 1

  node_config {
    machine_type = var.gke_gpu_single_machine_type
    disk_size_gb = 100
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]

    guest_accelerator {
      type  = var.gke_gpu_accelerator_type
      count = 1
      gpu_driver_installation_config {
        gpu_driver_version = "DEFAULT"
      }
    }

    # No gke-no-default-nvidia-gpu-device-plugin / nvidia.com/gpu.present labels here -- those exist
    # only to opt into our own chart's device-plugin/dcgm-exporter instead of GKE's bundled ones,
    # which is the opposite of what this suite wants.
    labels = {
      "ci-test.example.com/node-color" = "green"
    }
  }
}

resource "null_resource" "gpu_burn_managed" {
  count      = local.is_gpu_managed ? 1 : 0
  depends_on = [google_container_node_pool.gpu_managed, null_resource.restart_pods]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' apply -f -
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: gpu-burn-managed
        namespace: default
      spec:
        replicas: 1
        selector:
          matchLabels:
            app: gpu-burn-managed
        template:
          metadata:
            labels:
              app: gpu-burn-managed
              ci-test.example.com/pod-color: magenta
          spec:
            tolerations:
            - key: nvidia.com/gpu
              operator: Exists
              effect: NoSchedule
            nodeSelector:
              cloud.google.com/gke-nodepool: gpu-managed
            containers:
            - name: gpu-burn
              image: chrstnhntschl/gpu_burn:latest
              args: ["3600"]
              resources:
                limits:
                  nvidia.com/gpu: "1"
      EOF
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default rollout status deployment/gpu-burn-managed --timeout=10m || {
        echo "--- node allocatable ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}'
        echo "--- gpu-burn-managed pod events ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default describe pods -l app=gpu-burn-managed
        echo "--- gpu-burn-managed container logs ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default logs -l app=gpu-burn-managed --all-containers --tail=200 || true
        echo "--- kube-system nvidia-related pods ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n kube-system get pods -o wide | grep -i nvidia || true
        echo "--- gke-managed-system pods ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system get pods -o wide || true
        exit 1
      }
    EOT
  }
}

resource "null_resource" "dcgm_exporter_gke_managed_ready" {
  count      = local.is_gpu_managed ? 1 : 0
  depends_on = [google_container_node_pool.gpu_managed]
  provisioner "local-exec" {
    command = <<-EOT
      DS=""
      for i in $(seq 1 60); do
        DS=$(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system get daemonset -l app.kubernetes.io/name=gke-managed-dcgm-exporter -o name 2>/dev/null)
        [ -n "$DS" ] && break
        sleep 10
      done
      if [ -z "$DS" ]; then
        echo "--- GKE managed dcgm-exporter DaemonSet never appeared ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system get pods -o wide || true
        exit 0
      fi
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system rollout status "$DS" --timeout=15m || {
        echo "--- GKE managed dcgm-exporter pods never reached Ready ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system get pods -o wide || true
        for p in $(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system get pods -l app.kubernetes.io/name=gke-managed-dcgm-exporter -o name); do
          echo "-- describe $p --"
          kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system describe "$p" || true
          echo "-- logs $p --"
          kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system logs "$p" --all-containers --tail=200 || true
        done
      }
    EOT
  }
}

resource "null_resource" "gpu_managed_workload_ready" {
  count      = local.is_gpu_managed ? 1 : 0
  depends_on = [null_resource.restart_pods, null_resource.gpu_burn_managed, null_resource.dcgm_exporter_gke_managed_ready]
  provisioner "local-exec" {
    command = "sleep 360"
  }
}

#####################################################################
# gpu_operator: the NVIDIA GPU Operator installs everything the GPU needs on an Ubuntu node pool: the
# driver (Driver Manager), the container toolkit with CDI, and the device plugin. Nothing here uses GKE's
# own driver or device plugin, and nothing uses cos-gpu-installer. The chart's exporter is installed
# first and cannot start without a driver; it has to recover on its own once the Operator provides one.
#####################################################################
resource "google_container_node_pool" "gpu_operator" {
  count      = local.is_gpu_operator ? 1 : 0
  name       = "gpu-operator"
  cluster    = google_container_cluster.cwagent.name
  location   = google_container_cluster.cwagent.location
  node_count = 1

  node_config {
    machine_type = var.gke_gpu_single_machine_type
    disk_size_gb = 100
    # The Operator's Driver Manager supports Ubuntu with containerd only.
    image_type   = "UBUNTU_CONTAINERD"
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]

    guest_accelerator {
      type  = var.gke_gpu_accelerator_type
      count = 1
      gpu_driver_installation_config {
        gpu_driver_version = local.gke_driver_version
      }
    }

    # No nvidia.com/gpu.present: the Operator's node feature discovery sets it once the node is ready.
    labels = {
      "ci-test.example.com/node-color"          = "green"
      "gke-no-default-nvidia-gpu-device-plugin" = "true"
    }
  }
}

resource "null_resource" "gpu_operator_namespace" {
  count      = local.is_gpu_operator ? 1 : 0
  depends_on = [google_container_node_pool.gpu_operator, helm_release.aws_observability]
  provisioner "local-exec" {
    # The Operator's pods run at system priority, which GKE only admits in a namespace with a matching
    # ResourceQuota (NVIDIA's GKE guide).
    command = <<-EOT
      cat <<'EOF' | kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' apply -f -
      apiVersion: v1
      kind: Namespace
      metadata:
        name: gpu-operator
      ---
      apiVersion: v1
      kind: ResourceQuota
      metadata:
        name: gpu-operator-quota
        namespace: gpu-operator
      spec:
        hard:
          pods: 100
        scopeSelector:
          matchExpressions:
          - operator: In
            scopeName: PriorityClass
            values:
            - system-node-critical
            - system-cluster-critical
      EOF
    EOT
  }
}

resource "helm_release" "gpu_operator" {
  count      = local.is_gpu_operator ? 1 : 0
  name       = "gpu-operator"
  repository = var.nvidia_dra_repo
  chart      = "gpu-operator"
  version    = var.gpu_operator_version
  namespace  = "gpu-operator"
  values     = [local.gpu_operator_values_yaml]
  # The recovery check below waits for the result and records how long it took.
  wait    = false
  timeout = 900

  depends_on = [null_resource.gpu_operator_namespace]
}

resource "null_resource" "gpu_operator_recovery" {
  count      = local.is_gpu_operator ? 1 : 0
  depends_on = [helm_release.gpu_operator, null_resource.restart_pods]
  provisioner "local-exec" {
    command = <<-EOT
      kc() { kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' "$@"; }
      start=$(date +%s)
      DS=""
      for i in $(seq 1 60); do
        DS=$(kc -n ${kubernetes_namespace.cwagent.metadata[0].name} get daemonset -l k8s-app=dcgm-exporter -o name 2>/dev/null | head -1)
        [ -n "$DS" ] && break
        sleep 10
      done
      kc -n ${kubernetes_namespace.cwagent.metadata[0].name} rollout status "$DS" --timeout=20m || {
        echo "--- the chart's exporter never became Ready after the GPU Operator was installed ---"
        kc get pods -A -o wide || true
        kc -n gpu-operator describe pods || true
        kc -n ${kubernetes_namespace.cwagent.metadata[0].name} describe pods -l k8s-app=dcgm-exporter || true
        kc -n ${kubernetes_namespace.cwagent.metadata[0].name} logs -l k8s-app=dcgm-exporter --all-containers --tail=100 || true
        exit 1
      }
      echo "exporter Ready $(( $(date +%s) - start )) seconds after the GPU Operator install started"
    EOT
  }
}

resource "null_resource" "gpu_burn_operator" {
  count      = local.is_gpu_operator ? 1 : 0
  depends_on = [null_resource.gpu_operator_recovery]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' apply -f -
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: gpu-burn-operator
        namespace: default
      spec:
        replicas: 1
        selector:
          matchLabels:
            app: gpu-burn-operator
        template:
          metadata:
            labels:
              app: gpu-burn-operator
              ci-test.example.com/pod-color: magenta
          spec:
            tolerations:
            - key: nvidia.com/gpu
              operator: Exists
              effect: NoSchedule
            nodeSelector:
              cloud.google.com/gke-nodepool: gpu-operator
            containers:
            - name: gpu-burn
              image: chrstnhntschl/gpu_burn:latest
              args: ["3600"]
              resources:
                limits:
                  nvidia.com/gpu: "1"
      EOF
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default rollout status deployment/gpu-burn-operator --timeout=10m || {
        echo "--- gpu-burn-operator pod events ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n default describe pods -l app=gpu-burn-operator
        echo "--- gpu-operator pods ---"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gpu-operator get pods -o wide || true
        exit 1
      }
    EOT
  }
}

resource "null_resource" "gpu_operator_workload_ready" {
  count      = local.is_gpu_operator ? 1 : 0
  depends_on = [null_resource.restart_pods, null_resource.gpu_burn_operator]
  provisioner "local-exec" {
    command = "sleep 360"
  }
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
      %{if local.gpu_suite~}
      echo "--- dcgm-exporter pods ---"
      ${local.kubectl} get pods -o wide | grep -E '^(NAME|dcgm-exporter-)' || true
      for p in $(${local.kubectl} get pods -o name | grep -E '^pod/dcgm-exporter-'); do
        echo "-- describe $p --"
        ${local.kubectl} describe "$p" || true
        echo "-- logs $p --"
        ${local.kubectl} logs "$p" --all-containers --tail=200 --previous || true
        ${local.kubectl} logs "$p" --all-containers --tail=200 || true
      done
      %{endif~}
      %{if local.is_gpu_operator~}
      echo "--- gpu-operator pods ---"
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gpu-operator get pods -o wide || true
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' get clusterpolicy -o yaml || true
      %{endif~}
      %{if local.is_gpu_managed~}
      echo "--- GKE managed dcgm-exporter pods ---"
      kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system get pods -o wide || true
      for p in $(kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system get pods -l app.kubernetes.io/name=gke-managed-dcgm-exporter -o name); do
        echo "-- describe $p --"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system describe "$p" || true
        echo "-- logs $p --"
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system logs "$p" --all-containers --tail=200 --previous || true
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n gke-managed-system logs "$p" --all-containers --tail=200 || true
      done
      %{endif~}
    EOT
  }

  depends_on = [
    kubernetes_job_v1.otlp_load,
    null_resource.standard_workload_ready,
    null_resource.filters_workload_ready,
    null_resource.attr_limit_workload_ready,
    null_resource.gpu_filters_workload_ready,
    null_resource.gpu_workload_ready,
    null_resource.gpu_dra_workload_ready,
    null_resource.gpu_managed_workload_ready,
    null_resource.gpu_operator_workload_ready,
  ]
}

#####################################################################
# Run Go integration test from the runner (validates CloudWatch)
#####################################################################
resource "null_resource" "integration_test" {
  provisioner "local-exec" {
    working_dir = "${path.module}/../../../"
    command     = <<-EOT
      go test -tags integration ${var.test_dir} -p 1 -timeout 30m \
        -computeType=GKE \
        -region=${var.region} \
        -cwaCommitSha=${var.cwa_github_sha} \
        -gkeClusterName=${google_container_cluster.cwagent.name} \
        -gcpProject=${var.gcp_project} \
        -gcpZone=${var.gcp_zone} \
        -v
    EOT

    environment = {
      AWS_REGION = var.region
      # The standard suite's ground-truth tests (k8s_helpers_test.go's getGroundTruth) need a
      # kubeconfig. Without this, it falls back to ~/.kube/config, which does not exist on a CI
      # runner (confirmed: run 45377121910, 2026-11-24, "no such file or directory"). The path must
      # be absolute: local_sensitive_file.kubeconfig.filename is relative to path.module, but this
      # local-exec's working_dir is the repo root, so the raw relative string doesn't resolve there
      # (confirmed: run 45587877438, 2026-11-25, "stat ./kubeconfig: no such file or directory").
      KUBECONFIG = abspath(local_sensitive_file.kubeconfig.filename)

      # Read by filters/otlp_test.go's skipWithoutOTLP. Unused by every other suite.
      OTLP_ENDPOINT_IN_CHART = data.external.clone_helm_chart.result.otlp
    }
  }

  depends_on = [
    kubernetes_job_v1.otlp_load,
    null_resource.standard_workload_ready,
    null_resource.filters_workload_ready,
    null_resource.attr_limit_workload_ready,
    null_resource.gpu_filters_workload_ready,
    null_resource.gpu_workload_ready,
    null_resource.gpu_dra_workload_ready,
    null_resource.gpu_managed_workload_ready,
    null_resource.gpu_operator_workload_ready,
    null_resource.agent_diagnostics,
  ]
}
