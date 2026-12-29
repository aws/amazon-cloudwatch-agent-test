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
resource "google_container_cluster" "cwagent" {
  name = "cwa-gke-integ-${module.common.testing_id}"
  # standard only: regional (local.gcp_region, e.g. "us-east1"), not zonal. The resourcedetection gcp
  # provider is documented to set cloud.region only for regional GKE clusters, cloud.availability_zone
  # only for zonal ones -- confirmed directly from the agent's own resourcedetection log on a real run
  # of the attr_limit suite (which made the identical zonal->regional change first; see
  # terraform/gcp/gke's attr_limit locals on convert-gke-filters-attrlimit-to-helm). A regional
  # cluster's control plane is also replicated across the region's zones, unlike a zonal cluster's
  # single control plane -- worth re-checking TestControlPlaneSingleInstance's result here, since it
  # was confirmed as exactly 1 instance on a zonal cluster and may not hold on a regional one.
  # node_locations pins actual node placement to the single zone var.gcp_zone regardless, so this
  # doesn't change node count.
  location           = local.is_standard ? local.gcp_region : var.gcp_zone
  node_locations     = local.is_standard ? [var.gcp_zone] : null
  min_master_version = var.kubernetes_version
  network            = var.gcp_network_name
  subnetwork         = var.gcp_subnetwork_name

  initial_node_count = var.gke_node_count

  # The google provider defaults this to true, which would make terraform destroy fail.
  deletion_protection = false

  # Terraform drives the cluster over the public API server, so restrict it to the runner that created it.
  # runner_ip is required, so there is no path where this silently ends up open to all.
  master_authorized_networks_config {
    cidr_blocks {
      cidr_block = var.runner_ip
    }
  }

  dynamic "control_plane_endpoints_config" {
    for_each = var.use_dns_endpoint ? [1] : []
    content {
      dns_endpoint_config {
        allow_external_traffic = true
      }
    }
  }

  node_config {
    machine_type = var.gke_node_machine_type
    disk_size_gb = 50
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]

    # The standard suite pins its test workloads to this label, as the EKS stack does with its node
    # group (the EKS value is "blue"), and the tests read it back as a custom node label.
    labels = local.is_standard ? { "ci-test.example.com/node-color" = "blue" } : {}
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
  # How Terraform and kubectl reach the API server. The DNS endpoint has a publicly trusted certificate, so no
  # cluster CA is set for it.
  api_server_host = var.use_dns_endpoint ? "https://${google_container_cluster.cwagent.control_plane_endpoints_config[0].dns_endpoint_config[0].endpoint}" : "https://${google_container_cluster.cwagent.endpoint}"
  api_server_ca   = var.use_dns_endpoint ? null : google_container_cluster.cwagent.master_auth[0].cluster_ca_certificate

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
      cluster = merge(
        { server = local.api_server_host },
        local.api_server_ca == null ? {} : { "certificate-authority-data" = local.api_server_ca },
      )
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
  #   test_dir = ./test/gcp/gke          OTLP: default:otel agent plus a load generator
  #   test_dir = ./test/gcp/gke/standard OTel Container Insights checked in depth, with test workloads
  is_standard = var.test_dir == "./test/gcp/gke/standard"

  # TPU suites (chart solutions.tpu). tpu: one busy TPU node and one idle TPU node. tpu_filters: a busy node
  # in each of tpu-keep and tpu-drop, plus an idle node, with the otelFilters below.
  is_tpu = contains(["./test/gcp/gke/tpu", "./test/gcp/gke/tpu_filters"], var.test_dir)

  # Namespaces that each get one TPU workload pod. Must match the constants in test/gcp/gke/tpu and
  # test/gcp/gke/tpu_filters.
  tpu_workload_namespaces = lookup({
    "./test/gcp/gke/tpu"         = ["tpu-workload"]
    "./test/gcp/gke/tpu_filters" = ["tpu-keep", "tpu-drop"]
  }, var.test_dir, [])
  tpu_node_count = var.tpu_node_count != null ? var.tpu_node_count : length(local.tpu_workload_namespaces) + 1

  # The region var.gcp_zone (e.g. "us-east1-c") belongs to, by GCP's own <region>-<letter> zone-naming
  # convention -- same derivation as the Go regionFromZone() helper in the test code. Used only to make
  # the standard suite's cluster regional (see google_container_cluster.cwagent's own comment above).
  gcp_region = replace(var.gcp_zone, "/-[a-z]$/", "")

  # Must match serviceName in test/gcp/gke/gke_test.go -- the test derives the expected log stream
  # and the trace query filter from it.
  load_gen_service_name     = "gke-otlp-test-service"
  load_gen_duration_seconds = 180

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
    # solutions.tpu is on by default; it is set here so the suite does not depend on the default.
    "./test/gcp/gke/tpu" = {
      "otelContainerInsights.enabled"               = "true"
      "otelContainerInsights.logs.enabled"          = "false"
      "otelContainerInsights.solutions.tpu.enabled" = "true"
    }
    # Excludes tpu-drop (its TPU keeps the device series but loses pod attribution) and drops duty_cycle.
    "./test/gcp/gke/tpu_filters" = {
      "otelContainerInsights.enabled"               = "true"
      "otelContainerInsights.logs.enabled"          = "false"
      "otelContainerInsights.solutions.tpu.enabled" = "true"
      "otelFilters.namespaces.exclude[0]"           = "tpu-drop"
      "otelFilters.metricNames.exclude[0]"          = "duty_cycle"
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
    rm -rf ./helm-charts
    git clone -b ${var.helm_chart_branch} ${var.helm_chart_repo} ./helm-charts
    echo '{"status":"ready"}'
  EOT
  ]
}

resource "helm_release" "aws_observability" {
  name      = "amazon-cloudwatch-observability"
  chart     = "./helm-charts/charts/amazon-cloudwatch-observability"
  namespace = kubernetes_namespace.cwagent.metadata[0].name

  disable_webhooks = var.helm_disable_hooks
  wait             = var.helm_wait

  set = [for name, value in local.helm_values : { name = name, value = value }]

  depends_on = [
    data.external.clone_helm_chart,
    aws_iam_role_policy_attachment.cwagent_server_policy,
  ]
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
  count = local.is_standard ? 0 : 1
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
# TPU node pool and workloads (TPU suites only)
#####################################################################
# GKE taints TPU nodes with google.com/tpu=present:NoSchedule, which the chart's agent tolerates (the chart
# default is `tolerations: [{operator: Exists}]`; the agent ran on the TPU nodes of a real cluster).
# One node pool per TPU node: with a TPU topology set, GKE creates a single-host slice as a pool of exactly one
# node, so a pool of N nodes is rejected ("gang mode of size 1", seen on a real cluster).
resource "google_container_node_pool" "tpu" {
  count          = local.is_tpu ? local.tpu_node_count : 0
  name           = "tpu-pool-${count.index + 1}"
  cluster        = google_container_cluster.cwagent.name
  location       = google_container_cluster.cwagent.location
  node_locations = [var.gcp_zone]
  node_count     = 1

  placement_policy {
    type         = "COMPACT"
    tpu_topology = var.tpu_topology
  }

  node_config {
    machine_type = var.tpu_machine_type
    disk_size_gb = 100
    oauth_scopes = ["https://www.googleapis.com/auth/cloud-platform"]
  }
}

resource "kubernetes_namespace" "tpu_workload" {
  for_each = local.is_tpu ? toset(local.tpu_workload_namespaces) : toset([])
  metadata {
    name = each.key
  }
}

# One pod per namespace that keeps its TPU busy, so the chip reports a non-zero duty cycle and the device
# plugin attributes it to the pod. With the 4-chip default each pod fills a node; the remaining TPU node
# stays idle and must report device series with no pod attribution.
resource "kubernetes_deployment_v1" "tpu_load" {
  for_each = local.is_tpu ? toset(local.tpu_workload_namespaces) : toset([])
  metadata {
    name      = "tpu-load"
    namespace = kubernetes_namespace.tpu_workload[each.key].metadata[0].name
  }
  spec {
    replicas = 1
    selector { match_labels = { app = "tpu-load" } }
    template {
      metadata { labels = { app = "tpu-load" } }
      spec {
        node_selector = {
          "cloud.google.com/gke-tpu-accelerator" = var.tpu_accelerator
          "cloud.google.com/gke-tpu-topology"    = var.tpu_topology
        }
        toleration {
          key      = "google.com/tpu"
          operator = "Exists"
          effect   = "NoSchedule"
        }
        container {
          name    = "tpu-load"
          image   = var.tpu_load_image
          command = ["/bin/sh", "-c"]
          args = [<<-PY
            pip install --quiet "jax[tpu]" -f https://storage.googleapis.com/jax-releases/libtpu_releases.html && python - <<'EOF'
            import jax, jax.numpy as jnp
            x = jnp.ones((8192, 8192), dtype=jnp.bfloat16)
            while True:
                x = (x @ x).block_until_ready()
                x = x / jnp.max(x)
            EOF
          PY
          ]
          resources {
            requests = { "google.com/tpu" = tostring(var.tpu_chips_per_pod) }
            limits   = { "google.com/tpu" = tostring(var.tpu_chips_per_pod) }
          }
        }
      }
    }
  }
  wait_for_rollout = false
  depends_on       = [google_container_node_pool.tpu]
}

# Waits for the TPU pods, then 240 s for metrics to reach CloudWatch, as the standard suite does. A pod that
# is not ready does not stop the apply, so diagnostics and test results still appear.
resource "null_resource" "tpu_workload_ready" {
  count = local.is_tpu ? 1 : 0
  provisioner "local-exec" {
    command = <<-EOT
      for ns in ${join(" ", local.tpu_workload_namespaces)}; do
        kubectl --kubeconfig='${local_sensitive_file.kubeconfig.filename}' -n "$ns" rollout status deployment/tpu-load --timeout=900s \
          || echo "tpu-load in $ns not ready; continuing to diagnostics and tests"
      done
      sleep 240
    EOT
  }
  depends_on = [null_resource.restart_pods, kubernetes_deployment_v1.tpu_load]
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

  depends_on = [kubernetes_job_v1.otlp_load, null_resource.standard_workload_ready, null_resource.tpu_workload_ready]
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
    }
  }

  depends_on = [kubernetes_job_v1.otlp_load, null_resource.standard_workload_ready, null_resource.tpu_workload_ready, null_resource.agent_diagnostics]
}
