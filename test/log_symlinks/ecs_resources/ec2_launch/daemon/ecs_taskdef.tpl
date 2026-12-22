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
    "cpu": 128,
    "mountPoints": [
      {
        "readOnly": true,
        "containerPath": "/var/log/log-symlinks",
        "sourceVolume": "log_symlinks"
      }
    ],
    "memory": 512
  },
  {
    "name": "log-writer",
    "image": "alpine/socat:latest",
    "essential": true,
    "entryPoint": [
      "/bin/sh",
      "-c",
      "set -eu; cd /logs; mkdir -p real other links; : >plain.log; : >real/linked.log; : >real/indir.log; : >other/other.log; chown 1000:1000 real real/linked.log real/indir.log; chown 2000:2000 other other/other.log; chmod 600 other/other.log; ln -sfn ../real/linked.log links/file.log; ln -sfn real dir; ln -sfn ../other/other.log links/mismatch.log; chown -h 1000:1000 links/file.log dir links/mismatch.log; ls -lnR /logs; i=0; while true; do i=$((i+1)); echo log-symlinks-e2e plain $i >>plain.log; echo log-symlinks-e2e file-link $i >>real/linked.log; echo log-symlinks-e2e dir-link $i >>real/indir.log; echo log-symlinks-e2e owner-mismatch $i >>other/other.log; sleep 1; done"
    ],
    "logConfiguration": {
      "logDriver": "awslogs",
      "options": {
        "awslogs-region": "${region}",
        "awslogs-stream-prefix": "log-symlinks-writer",
        "awslogs-group": "${log_group}"
      }
    },
    "cpu": 64,
    "mountPoints": [
      {
        "readOnly": false,
        "containerPath": "/logs",
        "sourceVolume": "log_symlinks"
      }
    ],
    "memory": 64
  }
]
