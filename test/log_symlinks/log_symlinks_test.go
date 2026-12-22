// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package log_symlinks

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/environment/computetype"
	"github.com/aws/amazon-cloudwatch-agent-test/test/test_runner"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
)

// The agent config in resources/ uses these names. The log-writer container in
// ecs_resources/ec2_launch/daemon/ecs_taskdef.tpl creates the files and links
// and appends "log-symlinks-e2e <stream> <n>" to each file once per second:
//
//	plain.log                                root-owned file, no link
//	links/file.log -> ../real/linked.log     link and file owned by uid 1000
//	dir -> real, then dir/indir.log          link and file owned by uid 1000
//	links/mismatch.log -> ../other/other.log link owned by uid 1000, file by uid 2000 (mode 600)
//
// Neither uid has an entry in the agent image's /etc/passwd.
const (
	logGroupFormat = "/cwagent-integ-test/log-symlinks/%s" // instance ID
	marker         = "log-symlinks-e2e"

	configPath      = "resources/config.json"
	collectDuration = 1 * time.Minute

	cwPropagationAttempts = 6
	cwPropagationInterval = 15 * time.Second
)

var (
	collectedStreams = []string{"plain", "file-link", "dir-link"}
	// uid 1000 neither owns nor can read other.log, so the agent does not
	// collect it through the link owned by uid 1000 and this stream gets no
	// events.
	skippedStream = "owner-mismatch"
)

func init() {
	environment.RegisterEnvironmentMetaDataFlags()
}

// TestSymlinkedLogFiles checks that the agent container, running as root with
// the default capabilities, collects log files reached through symbolic links
// owned by a user that is not in the image's /etc/passwd.
func TestSymlinkedLogFiles(t *testing.T) {
	env := environment.GetEnvironmentMetaData()
	if env.ComputeType != computetype.ECS {
		t.Skipf("compute type %v is not covered by this test", env.ComputeType)
	}

	instances, err := awsservice.GetContainerInstances(env.EcsClusterArn)
	require.NoError(t, err)
	require.NotEmpty(t, instances, "no container instances in cluster %s", env.EcsClusterArn)
	logGroups := make([]string, 0, len(instances))
	for _, instance := range instances {
		logGroup := fmt.Sprintf(logGroupFormat, instance.EC2InstanceId)
		logGroups = append(logGroups, logGroup)
		defer awsservice.DeleteLogGroup(logGroup)
	}

	start := time.Now()
	require.NoError(t, (&test_runner.ECSAgentRunStrategy{}).RunAgentStrategy(env, configPath))
	time.Sleep(collectDuration)
	end := time.Now()

	for _, logGroup := range logGroups {
		require.True(t, awsservice.IsLogGroupExistsWithRetry(logGroup, cwPropagationAttempts, cwPropagationInterval),
			"log group %s was not created", logGroup)
		for _, stream := range collectedStreams {
			t.Run(stream, func(t *testing.T) {
				require.NoError(t, awsservice.ValidateLogsWithRetry(logGroup, stream, &start, &end,
					cwPropagationAttempts, cwPropagationInterval,
					awsservice.AssertLogsNotEmpty(),
					awsservice.AssertPerLog(awsservice.AssertLogContainsSubstring(fmt.Sprintf("%s %s ", marker, stream)))))
			})
		}
		// Checked after the other streams have events, so the agent has had
		// time to collect this file too if it were going to.
		t.Run(skippedStream, func(t *testing.T) {
			require.NotContains(t, awsservice.GetLogStreamNames(logGroup), skippedStream)
		})
	}
}
