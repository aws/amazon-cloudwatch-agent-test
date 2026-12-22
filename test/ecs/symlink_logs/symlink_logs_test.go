// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package symlink_logs

import (
	"fmt"
	"log"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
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
  - a symlink owned by a non-root user to a root-only file is not collected;
  - with auto_removal, rotated files reached through a directory symlink owned by a
    non-root user, in a directory that user owns, are collected and deleted.

Implementation:
The log-writer container in resources/ecs_taskdef.tpl creates the files and symlinks on
a task volume shared with the agent (links and readable files owned by uid 1000, the
root-only file owned by root with mode 0600) and appends one marker line per second to
each file. It also starts a new file under the rot directory link every 5 seconds, and
once a second writes how many of those files still exist and how many it has created to
status.log, which the agent also collects. The agent starts with resources/config.json,
which sends each file to its own stream in a log group named after the test's cluster.
*/

const (
	logGroupFormat = "/cwagent-integ-test/symlink-logs/%s" // cluster name, see resources/config.json
	marker         = "symlink-logs-e2e"

	fileLinkStream      = "file-link"
	directoryLinkStream = "directory-link"
	refusedStream       = "refused"
	rotatedStream       = "rotated"
	statusStream        = "status"

	// The agent task can start a few minutes before this test runs, and its log
	// events carry the time they were read.
	lookBack        = 10 * time.Minute
	collectDuration = 1 * time.Minute

	logGroupAttempts      = 20
	logGroupInterval      = 15 * time.Second
	cwPropagationAttempts = 6
	cwPropagationInterval = 15 * time.Second

	// The log-writer starts a new rotated file every 5 seconds, so collectDuration
	// covers about 12. With auto_removal working, the number left changes only by the
	// file being written and the one waiting to be removed; without it, it grows by
	// one per file created.
	minRotations       = 8
	maxRemainingGrowth = 4
)

var rotatedFilesPattern = regexp.MustCompile(`rotated-files remaining=(\d+) created=(\d+)`)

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
		"log group %s was not created: the agent sent no logs at all, not even status.log", logGroup)
	collectStart := time.Now()
	time.Sleep(collectDuration)
	end := time.Now()

	for _, stream := range []string{fileLinkStream, directoryLinkStream, rotatedStream} {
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

	checkRotatedFilesRemoved(t, logGroup, &collectStart, &end)
}

// checkRotatedFilesRemoved compares the first and last rotated-file counts the
// log-writer reported during the collection window. Without auto_removal deleting
// the files, the number left grows with every file created.
func checkRotatedFilesRemoved(t *testing.T, logGroup string, since, until *time.Time) {
	t.Helper()
	require.NoError(t, awsservice.ValidateLogsWithRetry(logGroup, statusStream, since, until,
		cwPropagationAttempts, cwPropagationInterval, awsservice.AssertLogsNotEmpty()))
	events, err := awsservice.GetLogsSince(logGroup, statusStream, since, until)
	require.NoError(t, err)
	var counts [][2]int
	for _, event := range events {
		m := rotatedFilesPattern.FindStringSubmatch(aws.ToString(event.Message))
		if m == nil {
			continue
		}
		remaining, _ := strconv.Atoi(m[1])
		created, _ := strconv.Atoi(m[2])
		counts = append(counts, [2]int{remaining, created})
	}
	require.NotEmpty(t, counts, "no rotated-file counts in %s/%s", logGroup, statusStream)
	first, last := counts[0], counts[len(counts)-1]
	log.Printf("Rotated files: %d left of %d created at the start of the window, %d left of %d created at the end",
		first[0], first[1], last[0], last[1])
	require.GreaterOrEqual(t, last[1]-first[1], minRotations, "the log-writer did not rotate enough files during the window")
	require.LessOrEqual(t, last[0]-first[0], maxRemainingGrowth,
		"auto_removal did not delete rotated files reached through a directory symlink owned by a non-root user")
}
