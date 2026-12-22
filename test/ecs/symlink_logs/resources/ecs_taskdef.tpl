[
  {
    "name": "cloudwatch_agent",
    "image": "${cwagent_image}",
    "essential": true,
    "secrets": [
      {
        "name": "CW_CONFIG_CONTENT",
        "valueFrom": "${cwagent_ssm_parameter_arn}"
      }
    ],
    "logConfiguration": {
      "logDriver": "awslogs",
      "options": {
        "awslogs-region": "${region}",
        "awslogs-stream-prefix": "${testing_id}",
        "awslogs-group": "${log_group}"
      }
    },
    "dependsOn": [
      {
        "containerName": "log-writer",
        "condition": "HEALTHY"
      }
    ],
    "cpu": 128,
    "mountPoints": [
      {
        "readOnly": false,
        "containerPath": "/data",
        "sourceVolume": "symlink_logs"
      }
    ],
    "memory": 512
  },
  {
    "name": "log-writer",
    "image": "public.ecr.aws/docker/library/busybox:stable",
    "essential": true,
    "entryPoint": [
      "/bin/sh",
      "-c",
      "set -e; mkdir -p /data/real /data/rotated; for f in file-link directory-link refused; do : > /data/real/$f.log; done; chown 1000:1000 /data/real/file-link.log /data/real/directory-link.log /data/rotated; chmod 644 /data/real/file-link.log /data/real/directory-link.log; chmod 600 /data/real/refused.log; ln -sfn real/file-link.log /data/file-link.log; ln -sfn real /data/app; ln -sfn real/refused.log /data/refused.log; ln -sfn rotated /data/rot; chown -h 1000:1000 /data/file-link.log /data/app /data/refused.log /data/rot; : > /data/status.log; ls -la /data /data/real; touch /data/ready; i=0; n=0; while true; do i=$((i+1)); if [ $((i % 5)) -eq 1 ]; then n=$((n+1)); : > /data/rotated/app.log.$n; chown 1000:1000 /data/rotated/app.log.$n; fi; for f in file-link directory-link refused; do echo \"symlink-logs-e2e $f $i\" >> /data/real/$f.log; done; echo \"symlink-logs-e2e rotated $i\" >> /data/rotated/app.log.$n; echo \"symlink-logs-e2e rotated-files remaining=$(ls /data/rotated | wc -l | tr -d ' ') created=$n\" >> /data/status.log; sleep 1; done"
    ],
    "healthCheck": {
      "command": ["CMD-SHELL", "test -f /data/ready"],
      "interval": 5,
      "timeout": 2,
      "retries": 3,
      "startPeriod": 5
    },
    "logConfiguration": {
      "logDriver": "awslogs",
      "options": {
        "awslogs-region": "${region}",
        "awslogs-stream-prefix": "symlink-logs-writer",
        "awslogs-group": "${log_group}"
      }
    },
    "cpu": 64,
    "mountPoints": [
      {
        "readOnly": false,
        "containerPath": "/data",
        "sourceVolume": "symlink_logs"
      }
    ],
    "memory": 64
  }
]
