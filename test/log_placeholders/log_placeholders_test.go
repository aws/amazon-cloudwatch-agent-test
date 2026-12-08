// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package log_placeholders

import (
	"fmt"
	"log"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/environment/computetype"
	"github.com/aws/amazon-cloudwatch-agent-test/test/test_runner"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
	"github.com/aws/amazon-cloudwatch-agent-test/util/common"
)

// The agent configs in resources/ use these names. {instance_id} keeps the log
// group unique per instance, so concurrent EC2 runs that all resolve to
// UNKNOWN-ASG do not share (or delete) each other's log group.
const (
	logGroupFormat = "/cwagent-integ-test/log-placeholders/%s/%s" // instance ID, ASG name
	marker         = "log-placeholders-e2e"

	// unknownASGName is what the agent uses when the instance is not in an
	// Auto Scaling group or the name cannot be determined.
	unknownASGName = "UNKNOWN-ASG"
	asgNameTagKey  = "aws:autoscaling:groupName"

	ec2ConfigPath     = "resources/config_ec2.json"
	ec2LogFilePath    = "/tmp/cwagent_log_placeholders_test.log"
	ec2LinesToWrite   = 10
	agentConfigOutput = "/opt/aws/amazon-cloudwatch-agent/bin/config.json"

	ecsConfigPath = "resources/config.json"
	// The writer container in ecs_resources/ec2_launch/daemon/ecs_taskdef.tpl
	// appends one marker line per second.
	ecsCollectDuration = 1 * time.Minute

	sleepForFlush         = 20 * time.Second
	cwPropagationAttempts = 6
	cwPropagationInterval = 15 * time.Second
)

// invalidLogNameChars matches the characters the agent replaces with "_" when
// it resolves {autoscaling_group_name}.
var invalidLogNameChars = regexp.MustCompile(`[^.\-_/#A-Za-z0-9]`)

func init() {
	environment.RegisterEnvironmentMetaDataFlags()
}

// TestAutoScalingGroupNamePlaceholder checks that {autoscaling_group_name} in
// log_group_name and log_stream_name resolves to the instance's sanitised Auto
// Scaling group name (ECS EC2 daemon, whose container instance is launched by
// an Auto Scaling group), or to UNKNOWN-ASG on a standalone EC2 instance.
func TestAutoScalingGroupNamePlaceholder(t *testing.T) {
	env := environment.GetEnvironmentMetaData()
	switch env.ComputeType {
	case computetype.ECS:
		testECSInAutoScalingGroup(t, env)
	case computetype.EC2:
		testEC2OutsideAutoScalingGroup(t, env)
	default:
		t.Skipf("compute type %v is not covered by this test", env.ComputeType)
	}
}

func testECSInAutoScalingGroup(t *testing.T, env *environment.MetaData) {
	instances, err := awsservice.GetContainerInstances(env.EcsClusterArn)
	require.NoError(t, err)
	require.NotEmpty(t, instances, "no container instances in cluster %s", env.EcsClusterArn)

	expected := make(map[string]string, len(instances)) // instance ID -> expected ASG name
	for _, instance := range instances {
		asgName := asgNameTag(t, instance.EC2InstanceId)
		require.NotEmpty(t, asgName, "container instance %s has no %s tag; this suite expects it to be launched by an Auto Scaling group", instance.EC2InstanceId, asgNameTagKey)
		expected[instance.EC2InstanceId] = invalidLogNameChars.ReplaceAllString(asgName, "_")
		log.Printf("Instance %s is in Auto Scaling group %q; expecting %q", instance.EC2InstanceId, asgName, expected[instance.EC2InstanceId])
	}
	for instanceID, asgName := range expected {
		defer awsservice.DeleteLogGroupAndStream(fmt.Sprintf(logGroupFormat, instanceID, asgName), asgName)
	}

	start := time.Now()
	require.NoError(t, (&test_runner.ECSAgentRunStrategy{}).RunAgentStrategy(env, ecsConfigPath))
	time.Sleep(ecsCollectDuration)
	end := time.Now()

	for instanceID, asgName := range expected {
		validateLogs(t, fmt.Sprintf(logGroupFormat, instanceID, asgName), asgName, &start, &end,
			awsservice.AssertLogsNotEmpty())
	}
}

func testEC2OutsideAutoScalingGroup(t *testing.T, env *environment.MetaData) {
	instanceID := env.InstanceId
	if instanceID == "" {
		instanceID = awsservice.GetInstanceId()
	}
	// The fallback is only meaningful if the instance really is outside an
	// Auto Scaling group. Fail loudly if the EC2 suite ever moves into one.
	require.Empty(t, asgNameTag(t, instanceID), "instance %s has a %s tag; this case expects an instance outside an Auto Scaling group", instanceID, asgNameTagKey)

	logGroup := fmt.Sprintf(logGroupFormat, instanceID, unknownASGName)
	defer awsservice.DeleteLogGroupAndStream(logGroup, unknownASGName)

	f, err := os.Create(ec2LogFilePath)
	require.NoError(t, err)
	defer os.Remove(ec2LogFilePath)
	defer f.Close()

	common.DeleteFile(common.AgentLogFile)
	common.TouchFile(common.AgentLogFile)
	start := time.Now()
	common.CopyFile(ec2ConfigPath, agentConfigOutput)
	require.NoError(t, common.StartAgent(agentConfigOutput, true, false))
	// Leave time between the start time and the first line, so the
	// GetLogEvents window does not miss it.
	time.Sleep(sleepForFlush)
	for i := 1; i <= ec2LinesToWrite; i++ {
		_, err = fmt.Fprintf(f, "%s %d\n", marker, i)
		require.NoError(t, err)
	}
	time.Sleep(sleepForFlush)
	common.StopAgent()
	end := time.Now()

	validateLogs(t, logGroup, unknownASGName, &start, &end,
		awsservice.AssertLogsCount(ec2LinesToWrite))
}

// validateLogs checks that the resolved log group exists and that its stream
// received marker events in the window.
func validateLogs(t *testing.T, logGroup, logStream string, start, end *time.Time, validators ...awsservice.LogEventsValidator) {
	t.Helper()
	require.True(t, awsservice.IsLogGroupExistsWithRetry(logGroup, cwPropagationAttempts, cwPropagationInterval),
		"log group %s was not created", logGroup)
	validators = append(validators, awsservice.AssertPerLog(awsservice.AssertLogContainsSubstring(marker)))
	require.NoError(t, awsservice.ValidateLogsWithRetry(logGroup, logStream, start, end,
		cwPropagationAttempts, cwPropagationInterval, validators...))
}

// asgNameTag returns the instance's aws:autoscaling:groupName tag, or "" when
// the instance has none.
func asgNameTag(t *testing.T, instanceID string) string {
	t.Helper()
	out, err := awsservice.DescribeInstances([]string{instanceID})
	require.NoError(t, err)
	for _, reservation := range out.Reservations {
		for _, instance := range reservation.Instances {
			for _, tag := range instance.Tags {
				if aws.ToString(tag.Key) == asgNameTagKey {
					return aws.ToString(tag.Value)
				}
			}
		}
	}
	return ""
}
