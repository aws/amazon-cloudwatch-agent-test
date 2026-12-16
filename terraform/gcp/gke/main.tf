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
  location            = (local.is_standard || local.is_attr_limit) ? local.gcp_region : var.gcp_zone
  node_locations      = (local.is_standard || local.is_attr_limit) ? [var.gcp_zone] : null
  min_master_version  = var.kubernetes_version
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
  is_standard   = var.test_dir == "./test/gcp/gke/standard"
  is_filters    = var.test_dir == "./test/gcp/gke/filters"
  is_attr_limit = var.test_dir == "./test/gcp/gke/attr_limit"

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
    "filters-e2e-node-keep"          = "v"
    "filters-e2e-node-drop"          = "v"
    "filters-e2e.example.com/drop-a" = "v"
    "filters-e2e.example.com/drop-b" = "v"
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
    low  = {}
    mid  = {}
    high = merge(local.al_high_pod_padding, {
      "app.kubernetes.io/part-of"                 = "attr-limit-test"
      "ci-test.example.com/aaa-sentinel-pod"      = "v"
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
  }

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
    git clone -b ${var.helm_chart_branch} https://github.com/aws-observability/helm-charts.git ./helm-charts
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
  values = local.is_filters ? [local.filters_values_yaml] : []

  depends_on = [
    data.external.clone_helm_chart,
    aws_iam_role_policy_attachment.cwagent_server_policy,
  ]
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
  count      = local.is_attr_limit ? 1 : 0
  name       = "attr-limit-mid"
  cluster    = google_container_cluster.cwagent.name
  # Must match the (regional) cluster's own location; node_locations pins the actual node to one zone.
  location        = local.gcp_region
  node_locations  = [var.gcp_zone]
  node_count = 1

  node_config {
    machine_type = var.gke_node_machine_type
    disk_size_gb = 50
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }
}

resource "google_container_node_pool" "attr_limit_high" {
  count      = local.is_attr_limit ? 1 : 0
  name       = "attr-limit-high"
  cluster    = google_container_cluster.cwagent.name
  # Must match the (regional) cluster's own location; node_locations pins the actual node to one zone.
  location        = local.gcp_region
  node_locations  = [var.gcp_zone]
  node_count = 1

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
  count = (local.is_standard || local.is_filters || local.is_attr_limit) ? 0 : 1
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
          "app"                                  = "filters-e2e"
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
    "vllm.conf" = <<-EOT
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
    "knative.conf" = <<-EOT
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
    "vllm-metrics" = <<-EOT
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
          "app"                                 = "filters-e2e-inference"
          "component"                            = "predictor"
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
  count      = local.is_filters ? 1 : 0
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

#####################################################################
# Diagnostics: surface agent pod state and logs in the job output so
# delivery failures are debuggable after the cluster is destroyed.
#####################################################################
resource "null_resource" "agent_diagnostics" {
  provisioner "local-exec" {
    command = <<-EOT
      ${local.kubectl} get pods -o wide || true
      ${local.kubectl} logs daemonset/cloudwatch-agent --tail=200 --prefix || true
    EOT
  }

  depends_on = [
    kubernetes_job_v1.otlp_load,
    null_resource.standard_workload_ready,
    null_resource.filters_workload_ready,
    null_resource.attr_limit_workload_ready,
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
    null_resource.agent_diagnostics,
  ]
}
