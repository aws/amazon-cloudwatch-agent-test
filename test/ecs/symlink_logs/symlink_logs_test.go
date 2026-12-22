// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package symlink_logs

import (
	"fmt"
	"log"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/environment/computetype"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
)

/*
Purpose:
The agent container image has no /etc/passwd, and on ECS Fargate the agent runs in it
as root with CAP_SETUID and CAP_SETGID by default. With the default
follow_symlinks: trusted, the agent checks every symlink on a file_path that root does
not own. This test checks that, in that setup:
  - a file reached through a symlink owned by a non-root user, to a file that user owns,
    is collected, both for a file symlink and for a directory symlink;
  - a symlink owned by a non-root user to a root-only file is not collected.

Implementation:
The log-writer container in resources/ecs_taskdef.tpl creates the files and symlinks on
a task volume shared with the agent (links and readable files owned by uid 1000, the
root-only file owned by root with mode 0600) and appends one marker line per second to
each file. The agent starts with resources/config.json, which sends each file to its own
stream in a log group named after the test's cluster.
*/

const (
	logGroupFormat = "/cwagent-integ-test/symlink-logs/%s" // cluster name, see resources/config.json
	marker         = "symlink-logs-e2e"

	fileLinkStream      = "file-link"
	directoryLinkStream = "directory-link"
	refusedStream       = "refused"

	// The agent task can start a few minutes before this test runs, and its log
	// events carry the time they were read.
	lookBack        = 10 * time.Minute
	collectDuration = 1 * time.Minute

	logGroupAttempts      = 20
	logGroupInterval      = 15 * time.Second
	cwPropagationAttempts = 6
	cwPropagationInterval = 15 * time.Second
)

func init() {
	environment.RegisterEnvironmentMetaDataFlags()
}

func TestSymlinkedLogFiles(t *testing.T) {
	env := environment.GetEnvironmentMetaData()
	if env.ComputeType != computetype.ECS {
		t.Skipf("compute type %v is not covered by this test", env.ComputeType)
	}
	require.NotEmpty(t, env.EcsClusterName, "cluster name is required to find the log group")
	logGroup := fmt.Sprintf(logGroupFormat, env.EcsClusterName)
	defer awsservice.DeleteLogGroup(logGroup)

	start := time.Now().Add(-lookBack)
	require.True(t, awsservice.IsLogGroupExistsWithRetry(logGroup, logGroupAttempts, logGroupInterval),
		"log group %s was not created: the agent did not collect any file reached through a symlink owned by a non-root user", logGroup)
	time.Sleep(collectDuration)
	end := time.Now()

	for _, stream := range []string{fileLinkStream, directoryLinkStream} {
		log.Printf("Checking that %s/%s received the file's lines", logGroup, stream)
		require.NoError(t, awsservice.ValidateLogsWithRetry(logGroup, stream, &start, &end,
			cwPropagationAttempts, cwPropagationInterval,
			awsservice.AssertLogsNotEmpty(),
			awsservice.AssertPerLog(awsservice.AssertLogContainsSubstring(fmt.Sprintf("%s %s ", marker, stream)))),
			"the agent did not collect the file through the %s symlink", stream)
	}

	// The collected streams prove the agent has been reading for collectDuration, so
	// the root-only file would have produced events by now if it were collected.
	require.NotContains(t, awsservice.GetLogStreamNames(logGroup), refusedStream,
		"the agent collected a root-only file through a symlink owned by a non-root user")
}
