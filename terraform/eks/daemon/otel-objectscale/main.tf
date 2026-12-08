# Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
# SPDX-License-Identifier: MIT
#
# Object-scale job: a cluster of three real nodes plus kwok fake nodes, with
# control-plane audit logging, and the chart installed with values.yaml.
#
#   node A  perf-role=measured (tainted)  the node agent under measurement
#   node B  perf-role=agents   (tainted)  cluster scraper, Target Allocators,
#                                         kube-state-metrics
#   node C  perf-role=tools               operator, kwok controller, tooling
#
# kwok nodes are created after the chart install, so the chart's
# pre-install hook Jobs cannot land on them. The rollout waits here only
# report; ./test/otel/objectscale decides whether the agents are healthy.

module "common" {
  source             = "../../../common"
  cwagent_image_repo = var.cwagent_image_repo
  cwagent_image_tag  = var.cwagent_image_tag
}

module "basic_components" {
  source = "../../../basic_components"
  region = var.region
}

locals {
  aws_eks      = "aws eks --region ${var.region}"
  cluster_name = "cwagent-eks-integ-${module.common.testing_id}"
  # The node roles, each a single node group of one node. Measured and agents
  # nodes are tainted so that nothing lands on them unless it tolerates the
  # taint; the chart tolerates every taint by default, so its node affinity in
  # values.yaml decides where each of its workloads goes.
  node_roles = {
    measured = { taint = true }
    agents   = { taint = true }
    tools    = { taint = false }
  }
  # The Target Allocators have no placement values in the chart; the operator
  # applies these from the AmazonCloudWatchAgent resources.
  target_allocator_placement = jsonencode({
    spec = {
      targetAllocator = {
        tolerations = [{ key = "perf-role", operator = "Equal", value = "agents", effect = "NoSchedule" }]
        affinity = {
          nodeAffinity = {
            requiredDuringSchedulingIgnoredDuringExecution = {
              nodeSelectorTerms = [{
                matchExpressions = [
                  { key = "eks.amazonaws.com/compute-type", operator = "NotIn", values = ["fargate"] },
                  { key = "type", operator = "NotIn", values = ["kwok"] },
                  { key = "perf-role", operator = "In", values = ["agents"] },
                ]
              }]
            }
          }
        }
      }
    }
  })
}

# EKS writes audit events to this log group. Creating it here gives it a
# retention period and deletes it with the cluster.
resource "aws_cloudwatch_log_group" "audit" {
  name              = "/aws/eks/${local.cluster_name}/cluster"
  retention_in_days = 1
}

resource "aws_eks_cluster" "this" {
  name                      = local.cluster_name
  role_arn                  = module.basic_components.role_arn
  version                   = var.k8s_version
  enabled_cluster_log_types = ["audit"]
  vpc_config {
    subnet_ids         = module.basic_components.public_subnet_ids
    security_group_ids = [module.basic_components.security_group]
  }
  depends_on = [aws_cloudwatch_log_group.audit]
}

resource "aws_eks_node_group" "this" {
  for_each        = local.node_roles
  cluster_name    = aws_eks_cluster.this.name
  node_group_name = "cwagent-objectscale-${each.key}-${module.common.testing_id}"
  node_role_arn   = aws_iam_role.node_role.arn
  subnet_ids      = module.basic_components.public_subnet_ids

  scaling_config {
    desired_size = 1
    max_size     = 1
    min_size     = 1
  }

  ami_type       = var.ami_type
  capacity_type  = "ON_DEMAND"
  disk_size      = 20
  instance_types = [var.instance_type]

  labels = {
    "perf-role" = each.key
  }

  dynamic "taint" {
    for_each = each.value.taint ? [each.key] : []
    content {
      key    = "perf-role"
      value  = taint.value
      effect = "NO_SCHEDULE"
    }
  }

  depends_on = [
    aws_iam_role_policy_attachment.node_AmazonEC2ContainerRegistryReadOnly,
    aws_iam_role_policy_attachment.node_AmazonEKS_CNI_Policy,
    aws_iam_role_policy_attachment.node_AmazonEKSWorkerNodePolicy,
  ]
}

resource "aws_iam_role" "node_role" {
  name = "cwagent-objectscale-Worker-Role-${module.common.testing_id}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "ec2.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy_attachment" "node_AmazonEKSWorkerNodePolicy" {
  policy_arn = "arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy"
  role       = aws_iam_role.node_role.name
}

resource "aws_iam_role_policy_attachment" "node_AmazonEKS_CNI_Policy" {
  policy_arn = "arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy"
  role       = aws_iam_role.node_role.name
}

resource "aws_iam_role_policy_attachment" "node_AmazonEC2ContainerRegistryReadOnly" {
  policy_arn = "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly"
  role       = aws_iam_role.node_role.name
}

resource "aws_iam_role" "pod_identity_role" {
  name = "cwagent-objectscale-pod-identity-${module.common.testing_id}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "pods.eks.amazonaws.com" }
      Action    = ["sts:AssumeRole", "sts:TagSession"]
    }]
  })
}

resource "aws_iam_role_policy_attachment" "pod_identity_CloudWatchAgentServerPolicy" {
  policy_arn = "arn:aws:iam::aws:policy/CloudWatchAgentServerPolicy"
  role       = aws_iam_role.pod_identity_role.name
}

resource "aws_eks_addon" "pod_identity_agent" {
  depends_on   = [aws_eks_node_group.this]
  cluster_name = aws_eks_cluster.this.name
  addon_name   = "eks-pod-identity-agent"
}

resource "null_resource" "kubectl" {
  depends_on = [aws_eks_cluster.this, aws_eks_node_group.this]
  provisioner "local-exec" {
    command = "${local.aws_eks} update-kubeconfig --name ${aws_eks_cluster.this.name}"
  }
}

# The chart's OTLP endpoint creates this log group; delete it with the cluster.
resource "null_resource" "otlp_log_group_cleanup" {
  triggers = {
    log_group = "/aws/cwagent/${aws_eks_cluster.this.name}/otlp"
    region    = var.region
  }
  provisioner "local-exec" {
    when    = destroy
    command = "aws logs delete-log-group --region ${self.triggers.region} --log-group-name ${self.triggers.log_group} || true"
  }
}

# --- Helm chart install ---

data "external" "clone_helm_chart" {
  program = ["bash", "-c", <<-EOT
    rm -rf ./helm-charts
    git clone -q -b ${var.helm_chart_branch} https://github.com/aws-observability/helm-charts.git ./helm-charts >&2
    echo "{\"status\":\"ready\",\"commit\":\"$(git -C ./helm-charts rev-parse HEAD)\"}"
  EOT
  ]
}

resource "helm_release" "aws_observability" {
  name             = "amazon-cloudwatch-observability"
  chart            = "./helm-charts/charts/amazon-cloudwatch-observability"
  namespace        = "amazon-cloudwatch"
  create_namespace = true

  values = [file("${path.module}/values.yaml")]
  set = [
    { name = "clusterName", value = aws_eks_cluster.this.name },
    { name = "region", value = var.region },
  ]

  depends_on = [
    aws_eks_addon.pod_identity_agent,
    null_resource.kubectl,
    data.external.clone_helm_chart,
    null_resource.otlp_log_group_cleanup,
  ]
}

resource "aws_eks_pod_identity_association" "cloudwatch_agent" {
  depends_on      = [helm_release.aws_observability]
  cluster_name    = aws_eks_cluster.this.name
  namespace       = "amazon-cloudwatch"
  service_account = "cloudwatch-agent"
  role_arn        = aws_iam_role.pod_identity_role.arn
}

module "agent_image" {
  source                  = "../../modules/agent_image"
  image                   = "${var.cwagent_image_repo}:${var.cwagent_image_tag}"
  use_chart_default_image = var.use_chart_default_image
  depends_on              = [helm_release.aws_observability, null_resource.kubectl]
}

resource "null_resource" "target_allocator_placement" {
  depends_on = [module.agent_image]
  triggers   = { timestamp = timestamp() }
  provisioner "local-exec" {
    command = <<-EOT
      set -eu
      for name in $(kubectl -n amazon-cloudwatch get amazoncloudwatchagents \
          -o jsonpath='{range .items[?(@.spec.targetAllocator.enabled==true)]}{.metadata.name}{"\n"}{end}'); do
        kubectl -n amazon-cloudwatch patch amazoncloudwatchagent "$name" --type=merge -p '${local.target_allocator_placement}'
      done
    EOT
  }
}

resource "null_resource" "restart_pods" {
  depends_on = [aws_eks_pod_identity_association.cloudwatch_agent, null_resource.target_allocator_placement]
  triggers   = { timestamp = timestamp() }
  provisioner "local-exec" {
    command = <<-EOT
      kubectl -n amazon-cloudwatch rollout restart daemonset/cloudwatch-agent || true
      kubectl -n amazon-cloudwatch rollout restart deployment/cloudwatch-agent-cluster-scraper || true
      for w in $(kubectl -n amazon-cloudwatch get daemonsets,deployments -o name); do
        kubectl -n amazon-cloudwatch rollout status "$w" --timeout=180s ||
          echo "::warning::$w did not finish rolling out; the test reports why"
      done
      kubectl -n amazon-cloudwatch get pods -o wide
    EOT
  }
}

# --- kwok ---

resource "null_resource" "kwok" {
  depends_on = [null_resource.restart_pods]
  provisioner "local-exec" {
    command = <<-EOT
      set -eu
      base=https://github.com/kubernetes-sigs/kwok/releases/download/${var.kwok_version}
      # EKS refuses a FlowSchema that references the exempt priority level, so
      # the controller's FlowSchema uses workload-high: node heartbeats and pod
      # status updates are not starved when the fixture is seeded.
      curl -fsSL "$base/kwok.yaml" | sed 's/^    name: exempt$/    name: workload-high/' | kubectl apply -f -
      kubectl apply -f "$base/stage-fast.yaml"
      kubectl -n kube-system patch deployment kwok-controller --type=strategic \
        -p '{"spec":{"template":{"spec":{"nodeSelector":{"perf-role":"tools"}}}}}'
      kubectl -n kube-system rollout status deployment/kwok-controller --timeout=180s
      for i in $(seq 0 $((${var.kwok_nodes} - 1))); do
        cat <<EOF | kubectl apply -f -
      apiVersion: v1
      kind: Node
      metadata:
        name: kwok-node-$i
        annotations:
          kwok.x-k8s.io/node: fake
          node.alpha.kubernetes.io/ttl: "0"
        labels:
          type: kwok
          kubernetes.io/arch: amd64
          kubernetes.io/os: linux
          kubernetes.io/hostname: kwok-node-$i
      spec:
        podCIDR: 198.18.$i.0/24
        podCIDRs: [198.18.$i.0/24]
        taints:
          - key: kwok.x-k8s.io/node
            value: fake
            effect: NoSchedule
      EOF
      done
      kubectl get nodes -L perf-role,type
    EOT
  }
}

# --- Test runner ---

resource "null_resource" "validator" {
  depends_on = [null_resource.kwok]
  triggers   = { always_run = timestamp() }

  provisioner "local-exec" {
    command = <<-EOT
      echo "Running the object-scale tests"
      cd ../../../..
      go test -tags integration -timeout 1h -v ${var.test_dir} \
        -eksClusterName=${aws_eks_cluster.this.name} \
        -computeType=EKS \
        -eksDeploymentStrategy=DAEMON \
        -region=${var.region} \
        -chartRef=${var.helm_chart_branch} \
        -chartCommit=${data.external.clone_helm_chart.result.commit} \
        -kwokNodes=${var.kwok_nodes}
    EOT
  }
}
