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
        "containerPath": "/var/log/log-placeholders",
        "sourceVolume": "log_placeholders"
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
      "i=0; while true; do i=$((i+1)); echo \"log-placeholders-e2e $i\" >> /logs/test.log; sleep 1; done"
    ],
    "logConfiguration": {
      "logDriver": "awslogs",
      "options": {
        "awslogs-region": "${region}",
        "awslogs-stream-prefix": "log-placeholders-writer",
        "awslogs-group": "${log_group}"
      }
    },
    "cpu": 64,
    "mountPoints": [
      {
        "readOnly": false,
        "containerPath": "/logs",
        "sourceVolume": "log_placeholders"
      }
    ],
    "memory": 64
  }
]
