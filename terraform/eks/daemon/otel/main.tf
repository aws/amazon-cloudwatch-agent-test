# Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
# SPDX-License-Identifier: MIT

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
  aws_eks = "aws eks --region ${var.region}"
}

resource "aws_eks_cluster" "this" {
  name     = "cwagent-eks-integ-${module.common.testing_id}"
  role_arn = module.basic_components.role_arn
  version  = var.k8s_version
  vpc_config {
    subnet_ids         = module.basic_components.public_subnet_ids
    security_group_ids = [module.basic_components.security_group]
  }
}

# EKS Node Group — 2x t3.medium with node-color=blue label
resource "aws_eks_node_group" "this" {
  cluster_name    = aws_eks_cluster.this.name
  node_group_name = "cwagent-otel-integ-node-${module.common.testing_id}"
  node_role_arn   = aws_iam_role.node_role.arn
  subnet_ids      = module.basic_components.public_subnet_ids

  scaling_config {
    desired_size = 2
    max_size     = 2
    min_size     = 2
  }

  ami_type       = var.ami_type
  capacity_type  = "ON_DEMAND"
  disk_size      = 20
  instance_types = [var.instance_type]

  labels = {
    "ci-test.example.com/node-color" = "blue"
  }

  depends_on = [
    aws_iam_role_policy_attachment.node_AmazonEC2ContainerRegistryReadOnly,
    aws_iam_role_policy_attachment.node_AmazonEKS_CNI_Policy,
    aws_iam_role_policy_attachment.node_AmazonEKSWorkerNodePolicy,
  ]
}

# EKS Node IAM Role
resource "aws_iam_role" "node_role" {
  name = "cwagent-otel-eks-Worker-Role-${module.common.testing_id}"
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

# Pod Identity IAM Role
resource "aws_iam_role" "pod_identity_role" {
  name = "cwagent-otel-pod-identity-${module.common.testing_id}"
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


# --- EKS Addon: Pod Identity agent ---

resource "aws_eks_addon" "pod_identity_agent" {
  depends_on   = [aws_eks_node_group.this]
  cluster_name = aws_eks_cluster.this.name
  addon_name   = "eks-pod-identity-agent"
}

# --- Karpenter Controller IAM Role (Pod Identity) ---

resource "aws_iam_role" "karpenter_controller" {
  name = "cwagent-otel-karpenter-${module.common.testing_id}"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "pods.eks.amazonaws.com" }
      Action    = ["sts:AssumeRole", "sts:TagSession"]
    }]
  })
}

resource "aws_iam_role_policy" "karpenter_controller" {
  name = "KarpenterControllerPolicy"
  role = aws_iam_role.karpenter_controller.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "EC2Permissions"
        Effect = "Allow"
        Action = [
          "ec2:CreateFleet",
          "ec2:CreateLaunchTemplate",
          "ec2:CreateTags",
          "ec2:DeleteLaunchTemplate",
          "ec2:DescribeAvailabilityZones",
          "ec2:DescribeImages",
          "ec2:DescribeInstances",
          "ec2:DescribeInstanceTypeOfferings",
          "ec2:DescribeInstanceTypes",
          "ec2:DescribeLaunchTemplates",
          "ec2:DescribeSecurityGroups",
          "ec2:DescribeSpotPriceHistory",
          "ec2:DescribeSubnets",
          "ec2:RunInstances",
          "ec2:TerminateInstances",
        ]
        Resource = "*"
      },
      {
        Sid      = "PassRoleToEC2"
        Effect   = "Allow"
        Action   = "iam:PassRole"
        Resource = aws_iam_role.node_role.arn
      },
      {
        Sid    = "IAMInstanceProfile"
        Effect = "Allow"
        Action = [
          "iam:AddRoleToInstanceProfile",
          "iam:CreateInstanceProfile",
          "iam:DeleteInstanceProfile",
          "iam:GetInstanceProfile",
          "iam:ListInstanceProfiles",
          "iam:RemoveRoleFromInstanceProfile",
          "iam:TagInstanceProfile",
        ]
        Resource = "*"
      },
      {
        Sid      = "EKSPermissions"
        Effect   = "Allow"
        Action   = "eks:DescribeCluster"
        Resource = aws_eks_cluster.this.arn
      },
      {
        Sid      = "SSMGetParameter"
        Effect   = "Allow"
        Action   = "ssm:GetParameter"
        Resource = "arn:aws:ssm:${var.region}::parameter/aws/service/*"
      },
      {
        Sid      = "PricingPermissions"
        Effect   = "Allow"
        Action   = "pricing:GetProducts"
        Resource = "*"
      },
    ]
  })
}

# Karpenter Pod Identity Association
resource "aws_eks_pod_identity_association" "karpenter_controller" {
  depends_on      = [aws_eks_addon.pod_identity_agent]
  cluster_name    = aws_eks_cluster.this.name
  namespace       = "kube-system"
  service_account = "karpenter"
  role_arn        = aws_iam_role.karpenter_controller.arn
}

# Tag subnets and security group for Karpenter discovery
resource "aws_ec2_tag" "subnet_karpenter" {
  count       = length(module.basic_components.public_subnet_ids)
  resource_id = module.basic_components.public_subnet_ids[count.index]
  key         = "karpenter.sh/discovery"
  value       = aws_eks_cluster.this.name
}

resource "aws_ec2_tag" "sg_karpenter" {
  resource_id = module.basic_components.security_group
  key         = "karpenter.sh/discovery"
  value       = aws_eks_cluster.this.name
}

# --- Update kubeconfig ---

resource "null_resource" "kubectl" {
  depends_on = [aws_eks_cluster.this, aws_eks_node_group.this]
  provisioner "local-exec" {
    command = "${local.aws_eks} update-kubeconfig --name ${aws_eks_cluster.this.name}"
  }
}

# --- Karpenter Helm install ---

resource "helm_release" "karpenter" {
  name             = "karpenter"
  repository       = "oci://public.ecr.aws/karpenter"
  chart            = "karpenter"
  version          = var.karpenter_version
  namespace        = "kube-system"
  create_namespace = false

  set = [
    { name = "settings.clusterName", value = aws_eks_cluster.this.name },
    { name = "settings.clusterEndpoint", value = aws_eks_cluster.this.endpoint },
    { name = "controller.resources.requests.cpu", value = "100m" },
    { name = "controller.resources.requests.memory", value = "256Mi" },
  ]

  # The controller needs its IAM policy until its nodes are gone, so keep the
  # policy until this release (and everything that depends on it) is destroyed.
  depends_on = [
    aws_eks_addon.pod_identity_agent,
    aws_eks_pod_identity_association.karpenter_controller,
    aws_iam_role_policy.karpenter_controller,
    null_resource.kubectl,
  ]
}

# --- Karpenter NodePool + EC2NodeClass (minimal, for metric generation) ---

resource "null_resource" "karpenter_nodepool" {
  depends_on = [helm_release.karpenter]
  provisioner "local-exec" {
    command = <<-EOT
      echo "Waiting for Karpenter controller to be ready..."
      kubectl wait --for=condition=available deployment/karpenter -n kube-system --timeout=300s
      echo "Restarting Karpenter to ensure Pod Identity credentials are loaded..."
      kubectl rollout restart deployment/karpenter -n kube-system
      kubectl rollout status deployment/karpenter -n kube-system --timeout=120s
      sleep 30
      cat <<'EOF' | kubectl apply -f -
      apiVersion: karpenter.sh/v1
      kind: NodePool
      metadata:
        name: default
      spec:
        template:
          spec:
            taints:
              - key: karpenter-test
                value: "true"
                effect: NoSchedule
            nodeClassRef:
              group: karpenter.k8s.aws
              kind: EC2NodeClass
              name: default
            requirements:
              - key: "karpenter.k8s.aws/instance-category"
                operator: In
                values: ["c", "m", "r", "t"]
              - key: "karpenter.k8s.aws/instance-size"
                operator: In
                values: ["medium", "large", "xlarge"]
              - key: "kubernetes.io/arch"
                operator: In
                values: ["amd64"]
              - key: "karpenter.sh/capacity-type"
                operator: In
                values: ["on-demand"]
        limits:
          cpu: "4"
          memory: "8Gi"
        disruption:
          consolidationPolicy: WhenEmpty
          consolidateAfter: 60s
      ---
      apiVersion: karpenter.k8s.aws/v1
      kind: EC2NodeClass
      metadata:
        name: default
      spec:
        role: "${aws_iam_role.node_role.name}"
        amiSelectorTerms:
          - alias: al2023@latest
        subnetSelectorTerms:
          - tags:
              karpenter.sh/discovery: "${aws_eks_cluster.this.name}"
        securityGroupSelectorTerms:
          - tags:
              karpenter.sh/discovery: "${aws_eks_cluster.this.name}"
      EOF
    EOT
  }
  # Karpenter launches its nodes outside Terraform, so destroying the cluster
  # leaves them running. Delete the NodePool and EC2NodeClass while Karpenter
  # and its IAM policy still exist, and wait for its nodes to terminate before
  # the controller and cluster go.
  provisioner "local-exec" {
    when    = destroy
    command = <<-EOT
      kubectl delete nodepool default --ignore-not-found --timeout=300s || true
      kubectl wait --for=delete nodeclaim --all --timeout=300s || {
        echo "Karpenter NodeClaims still present after 300s; their instances may be left running:"
        kubectl get nodeclaim -o wide || true
      }
      # The EC2NodeClass finalizer removes the instance profile and launch
      # templates Karpenter created for this class.
      kubectl delete ec2nodeclass default --ignore-not-found --timeout=120s || true
    EOT
  }
}

# --- Karpenter scale-trigger workload: forces provisioning of a new node ---

resource "null_resource" "karpenter_scale_trigger" {
  depends_on = [null_resource.karpenter_nodepool]
  provisioner "local-exec" {
    command = <<-EOT
      echo "Waiting for EC2NodeClass to become ready..."
      for i in $(seq 1 60); do
        STATUS=$(kubectl get ec2nodeclass default -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)
        if [ "$STATUS" = "True" ]; then
          echo "EC2NodeClass ready after $${i}0s"
          break
        fi
        sleep 10
      done
      cat <<'EOF' | kubectl apply -f -
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: karpenter-scale-trigger
        namespace: default
      spec:
        replicas: 1
        selector:
          matchLabels:
            app: karpenter-scale-trigger
        template:
          metadata:
            labels:
              app: karpenter-scale-trigger
          spec:
            containers:
            - name: pause
              image: registry.k8s.io/pause:3.9
              resources:
                requests:
                  cpu: "1500m"
                  memory: "3Gi"
            tolerations:
            - key: "karpenter-test"
              operator: "Exists"
              effect: "NoSchedule"
      EOF
      echo "Waiting for Karpenter to provision node..."
      kubectl wait --for=condition=available deployment/karpenter-scale-trigger --timeout=600s
    EOT
  }
  provisioner "local-exec" {
    when    = destroy
    command = "kubectl delete deployment karpenter-scale-trigger -n default --ignore-not-found --timeout=60s || true"
  }
}

# --- KEDA Helm install ---

resource "helm_release" "keda" {
  name             = "keda"
  repository       = "https://kedacore.github.io/charts"
  chart            = "keda"
  version          = var.keda_version
  namespace        = "keda"
  create_namespace = true

  set = [
    { name = "resources.operator.requests.cpu", value = "100m" },
    { name = "resources.operator.requests.memory", value = "128Mi" },
    { name = "prometheus.metricServer.enabled", value = "true" },
    { name = "prometheus.operator.enabled", value = "true" },
  ]

  depends_on = [
    aws_eks_node_group.this,
    null_resource.kubectl,
  ]
}

# --- KEDA test workload: nginx-keda with cron ScaledObject ---

resource "kubernetes_deployment_v1" "nginx_keda" {
  depends_on = [aws_eks_node_group.this]
  metadata {
    name      = "nginx-keda"
    namespace = "default"
  }
  spec {
    replicas = 1
    selector { match_labels = { app = "nginx-keda" } }
    template {
      metadata { labels = { app = "nginx-keda" } }
      spec {
        node_selector = { "ci-test.example.com/node-color" = "blue" }
        container {
          name  = "nginx"
          image = "public.ecr.aws/nginx/nginx:latest"
          port { container_port = 80 }
          resources { requests = { cpu = "10m", memory = "32Mi" } }
        }
      }
    }
  }
}

resource "null_resource" "keda_scaled_object" {
  depends_on = [helm_release.keda, kubernetes_deployment_v1.nginx_keda]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl apply -f -
      apiVersion: keda.sh/v1alpha1
      kind: ScaledObject
      metadata:
        name: nginx-keda-scaledobject
        namespace: default
      spec:
        scaleTargetRef:
          name: nginx-keda
        minReplicaCount: 1
        maxReplicaCount: 3
        pollingInterval: 15
        triggers:
          - type: cron
            metadata:
              timezone: "UTC"
              start: "0 0 * * *"
              end: "59 23 * * *"
              desiredReplicas: "1"
      EOF
    EOT
  }
  provisioner "local-exec" {
    when    = destroy
    command = "kubectl delete scaledobject nginx-keda-scaledobject -n default --timeout=60s 2>/dev/null || true"
  }
}

resource "null_resource" "keda_scaled_job" {
  depends_on = [helm_release.keda, null_resource.kubectl]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl apply -f -
      apiVersion: keda.sh/v1alpha1
      kind: ScaledJob
      metadata:
        name: keda-test-scaledjob
        namespace: default
      spec:
        jobTargetRef:
          template:
            spec:
              nodeSelector:
                ci-test.example.com/node-color: blue
              containers:
                - name: echo
                  image: busybox:1.36
                  command: ["echo", "keda-scaled-job-test"]
                  resources:
                    requests:
                      cpu: 10m
                      memory: 16Mi
              restartPolicy: Never
          backoffLimit: 1
        pollingInterval: 30
        maxReplicaCount: 1
        triggers:
          - type: cron
            metadata:
              timezone: "UTC"
              start: "0 0 * * *"
              end: "59 23 * * *"
              desiredReplicas: "1"
      EOF
    EOT
  }
  provisioner "local-exec" {
    when    = destroy
    command = "kubectl delete scaledjob keda-test-scaledjob -n default --timeout=60s 2>/dev/null || true"
  }
}

# --- Helm chart install ---

data "external" "clone_helm_chart" {
  program = ["bash", "-c", <<-EOT
    rm -rf ./helm-charts
    git clone -b ${var.helm_chart_branch} https://github.com/aws-observability/helm-charts.git ./helm-charts
    echo '{"status":"ready"}'
  EOT
  ]
}

resource "helm_release" "aws_observability" {
  name             = "amazon-cloudwatch-observability"
  chart            = "./helm-charts/charts/amazon-cloudwatch-observability"
  namespace        = "amazon-cloudwatch"
  create_namespace = true

  set = [
    { name = "clusterName", value = aws_eks_cluster.this.name },
    { name = "region", value = var.region },
    { name = "otelContainerInsights.enabled", value = "true" },
    { name = "otelContainerInsights.solutions.karpenter.enabled", value = "true" },
    { name = "otelContainerInsights.solutions.keda.enabled", value = "true" },
  ]

  depends_on = [
    aws_eks_addon.pod_identity_agent,
    null_resource.kubectl,
    data.external.clone_helm_chart,
    helm_release.karpenter,
    helm_release.keda,
  ]
}

# --- Pod Identity association (after Helm creates the service account) ---

resource "aws_eks_pod_identity_association" "cloudwatch_agent" {
  depends_on      = [helm_release.aws_observability]
  cluster_name    = aws_eks_cluster.this.name
  namespace       = "amazon-cloudwatch"
  service_account = "cloudwatch-agent"
  role_arn        = aws_iam_role.pod_identity_role.arn
}

# --- Patch agent image (both DaemonSet and cluster-scraper) ---

resource "null_resource" "update_image" {
  depends_on = [helm_release.aws_observability, null_resource.kubectl]
  triggers   = { timestamp = timestamp() }
  provisioner "local-exec" {
    command = <<-EOT
      sleep 30
      kubectl -n amazon-cloudwatch patch AmazonCloudWatchAgent cloudwatch-agent --type='json' \
        -p='[{"op": "replace", "path": "/spec/image", "value": "${var.cwagent_image_repo}:${var.cwagent_image_tag}"}]'
      kubectl -n amazon-cloudwatch patch AmazonCloudWatchAgent cloudwatch-agent-cluster-scraper --type='json' \
        -p='[{"op": "replace", "path": "/spec/image", "value": "${var.cwagent_image_repo}:${var.cwagent_image_tag}"}]' 2>/dev/null || true
      sleep 10
    EOT
  }
}

# --- Restart pods to pick up Pod Identity + new image ---

resource "null_resource" "restart_pods" {
  depends_on = [aws_eks_pod_identity_association.cloudwatch_agent, null_resource.update_image]
  triggers   = { timestamp = timestamp() }
  provisioner "local-exec" {
    command = <<-EOT
      kubectl -n amazon-cloudwatch rollout restart daemonset/cloudwatch-agent
      kubectl -n amazon-cloudwatch rollout restart deployment/cloudwatch-agent-cluster-scraper 2>/dev/null || true
      kubectl -n amazon-cloudwatch rollout status daemonset/cloudwatch-agent --timeout=120s
      kubectl -n amazon-cloudwatch rollout status deployment/cloudwatch-agent-cluster-scraper --timeout=120s 2>/dev/null || true
    EOT
  }
}

# --- Test workload: nginx ---

resource "kubernetes_deployment_v1" "nginx_test" {
  depends_on = [aws_eks_node_group.this]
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
}

# --- KSM test workloads ---

resource "kubernetes_stateful_set_v1" "ksm_statefulset" {
  depends_on = [aws_eks_node_group.this]
  metadata {
    name      = "ksm-test-statefulset"
    namespace = "default"
  }
  spec {
    replicas     = 1
    service_name = kubernetes_service_v1.ksm_statefulset_headless.metadata[0].name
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

resource "kubernetes_service_v1" "ksm_statefulset_headless" {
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
}

resource "kubernetes_cron_job_v1" "ksm_cronjob" {
  depends_on = [aws_eks_node_group.this]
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
}

resource "kubernetes_job_v1" "ksm_job" {
  depends_on = [aws_eks_node_group.this]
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
}

resource "null_resource" "ksm_replicaset" {
  depends_on = [aws_eks_node_group.this, null_resource.kubectl]
  provisioner "local-exec" {
    command = <<-EOT
      cat <<'EOF' | kubectl apply -f -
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

# --- Test runner ---

# --- Apply test taints to first node in standard node group ---

resource "null_resource" "apply_test_taints" {
  depends_on = [null_resource.restart_pods, null_resource.kubectl]
  triggers   = { always_run = timestamp() }
  provisioner "local-exec" {
    command = <<-EOT
      NODE=$(kubectl get nodes -l "node.kubernetes.io/instance-type=${var.instance_type}" -o jsonpath='{.items[0].metadata.name}')
      kubectl taint nodes "$NODE" \
        ci-test.example.com/dedicated=gpu:NoSchedule \
        ci-test.example.com/team=ml:NoSchedule \
        --overwrite
      echo "Applied test taints to $NODE"
    EOT
  }
}

# --- Test runner ---

resource "null_resource" "validator" {
  depends_on = [
    null_resource.restart_pods,
    null_resource.apply_test_taints,
    kubernetes_deployment_v1.nginx_test,
    null_resource.karpenter_scale_trigger,
    null_resource.keda_scaled_object,
    null_resource.keda_scaled_job,
  ]

  triggers = { always_run = timestamp() }

  provisioner "local-exec" {
    command = <<-EOT
      echo "Running OTEL standard cluster integration tests"
      cd ../../../..

      echo "Waiting 4 minutes for metrics to propagate..."
      sleep 240

      go test -tags integration -timeout 1h -v ${var.test_dir} \
        -eksClusterName=${aws_eks_cluster.this.name} \
        -computeType=EKS \
        -eksDeploymentStrategy=DAEMON \
        -region=${var.region}

      echo "Running OTEL solutions tests (Karpenter)..."
      go test -tags integration -timeout 1h -v ./test/otel/solutions/karpenter/... \
        -eksClusterName=${aws_eks_cluster.this.name} \
        -computeType=EKS \
        -eksDeploymentStrategy=DAEMON \
        -region=${var.region}

      echo "Running OTEL solutions tests (KEDA)..."
      echo "Waiting 2 additional minutes for KEDA metrics to propagate..."
      sleep 120
      go test -tags integration -timeout 1h -v ./test/otel/solutions/keda/... \
        -eksClusterName=${aws_eks_cluster.this.name} \
        -computeType=EKS \
        -eksDeploymentStrategy=DAEMON \
        -region=${var.region}
    EOT
  }
}
