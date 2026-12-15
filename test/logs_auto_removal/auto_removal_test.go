// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build linux

package logs_auto_removal

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
	"github.com/aws/amazon-cloudwatch-agent-test/util/common"
)

const (
	configOutputPath      = "/opt/aws/amazon-cloudwatch-agent/bin/config.json"
	sleepForFlush         = 20 * time.Second
	cwPropagationAttempts = 6
	cwPropagationInterval = 15 * time.Second
	agentBinaryName       = "amazon-cloudwatch-agent"
	agentStateDir         = "/opt/aws/amazon-cloudwatch-agent/logs/state"
	deletedSuffix         = " (deleted)"
	logLinePadding        = 1000
	releasedFileSize      = 256 << 20
	recreatedFileSize     = 128 << 20
	resumeFirstBatch      = 500
	resumeSecondBatch     = 500
	resumeNewerLines      = 100
	fileOpenTimeout       = time.Minute
	deletedFileTimeout    = 9 * time.Minute
	autoRemovalTimeout    = 3 * time.Minute
	agentLogLineTimeout   = time.Minute
	pollInterval          = time.Second
	slowPollInterval      = 15 * time.Second
)

func init() {
	environment.RegisterEnvironmentMetaDataFlags()
}

// TestAutoRemovalReleasesDeletedFile deletes an older file that the agent cannot finish
// uploading and checks that the agent closes it and its disk space is freed.
func TestAutoRemovalReleasesDeletedFile(t *testing.T) {
	pattern := "/tmp/cwagent_ar_released.log"
	older, newer := pattern+"1", pattern+"2"
	resetAutoRemovalFiles(pattern)
	defer resetAutoRemovalFiles(pattern)

	startAutoRemovalAgent(t, "resources/config_auto_removal_unreachable.json")
	defer common.StopAgent()

	f := createLogFile(t, older)
	writeIndexedLines(t, f, "released", 0, 10)
	require.True(t, waitFor(func() bool { return agentHolds(t, older) }, fileOpenTimeout, pollInterval), "agent did not open %s", older)
	writeBytes(t, f, "released", releasedFileSize)
	require.NoError(t, f.Close())
	setModTime(t, older, time.Now().Add(-time.Minute))

	createNewerLogFile(t, newer, "released-newer")
	require.True(t, waitFor(func() bool { return agentHolds(t, newer) }, fileOpenTimeout, pollInterval), "agent did not open %s", newer)

	freeBefore := freeBytes(t, filepath.Dir(older))
	require.NoError(t, os.Remove(older))
	require.True(t, agentHoldsDeleted(t, older), "agent does not hold %s open after deletion", older)
	t.Logf("Free bytes before deletion %d, after deletion %d", freeBefore, freeBytes(t, filepath.Dir(older)))

	released := waitFor(func() bool { return !agentHoldsDeleted(t, older) }, deletedFileTimeout, slowPollInterval)
	require.True(t, released, "agent still holds deleted file %s open after %s", older, deletedFileTimeout)
	assert.GreaterOrEqual(t, freeBytes(t, filepath.Dir(older))-freeBefore, int64(releasedFileSize*9/10))
	assert.True(t, agentLogContains(fmt.Sprintf("File %s was deleted, but file content is not tailed completely.", older)))
	assert.FileExists(t, newer)
}

// TestAutoRemovalKeepsRecreatedFile replaces an older file while the agent is still
// uploading it and checks that auto_removal does not delete the new file.
func TestAutoRemovalKeepsRecreatedFile(t *testing.T) {
	instanceId := autoRemovalInstanceId()
	defer awsservice.DeleteLogGroupAndStream(instanceId+"-auto-removal-recreated", instanceId)
	pattern := "/tmp/cwagent_ar_recreated.log"
	older, newer := pattern+"1", pattern+"2"
	resetAutoRemovalFiles(pattern)
	defer resetAutoRemovalFiles(pattern)

	startAutoRemovalAgent(t, "resources/config_auto_removal_recreated.json")
	defer common.StopAgent()

	f := createLogFile(t, older)
	writeIndexedLines(t, f, "recreated", 0, 10)
	require.True(t, waitFor(func() bool { return agentHolds(t, older) }, fileOpenTimeout, pollInterval), "agent did not open %s", older)
	writeBytes(t, f, "recreated", recreatedFileSize)
	require.NoError(t, f.Close())
	setModTime(t, older, time.Now().Add(-time.Minute))

	newerInfo := createNewerLogFile(t, newer, "recreated-newer")
	require.True(t, waitFor(func() bool { return agentHolds(t, newer) }, fileOpenTimeout, pollInterval), "agent did not open %s", newer)
	require.True(t, agentHolds(t, older), "agent finished %s before it was replaced", older)

	require.NoError(t, os.Remove(older))
	content := "recreated file\n"
	require.NoError(t, os.WriteFile(older, []byte(content), 0644))
	setModTime(t, older, newerInfo.ModTime().Add(-time.Hour))

	released := waitFor(func() bool { return !agentHoldsDeleted(t, older) }, deletedFileTimeout, slowPollInterval)
	require.True(t, released, "agent still holds deleted file %s open after %s", older, deletedFileTimeout)
	finished := waitFor(func() bool {
		return agentLogContains("Skipping auto removal of "+older) || agentLogContains("Successfully removed file "+older)
	}, agentLogLineTimeout, pollInterval)
	require.True(t, finished, "agent did not finish auto removal of %s", older)

	got, err := os.ReadFile(older)
	require.NoError(t, err, "recreated file %s was removed", older)
	assert.Equal(t, content, string(got))
	assert.True(t, agentLogContains("Skipping auto removal of "+older))
	assert.FileExists(t, newer)
}

// TestAutoRemovalResumesPartlyReadFile appends to a file while the agent is stopped,
// starts the agent with a newer file, and checks that the rest of the older file is
// uploaded before it is removed.
func TestAutoRemovalResumesPartlyReadFile(t *testing.T) {
	instanceId := autoRemovalInstanceId()
	logGroup := instanceId + "-auto-removal-resume"
	defer awsservice.DeleteLogGroupAndStream(logGroup, instanceId)
	pattern := "/tmp/cwagent_ar_resume.log"
	older, newer := pattern+"1", pattern+"2"
	resetAutoRemovalFiles(pattern)
	defer resetAutoRemovalFiles(pattern)

	configPath := "resources/config_auto_removal_resume.json"
	start := time.Now()
	startAutoRemovalAgent(t, configPath)
	time.Sleep(sleepForFlush)
	f := createLogFile(t, older)
	writeIndexedLines(t, f, "resume-older", 0, resumeFirstBatch)
	time.Sleep(sleepForFlush)
	common.StopAgent()
	require.FileExists(t, older)

	writeIndexedLines(t, f, "resume-older", resumeFirstBatch, resumeSecondBatch)
	require.NoError(t, f.Close())
	setModTime(t, older, time.Now().Add(-time.Minute))
	nf := createLogFile(t, newer)
	writeIndexedLines(t, nf, "resume-newer", 0, resumeNewerLines)
	require.NoError(t, nf.Close())

	startAutoRemovalAgent(t, configPath)
	defer common.StopAgent()
	removed := waitFor(func() bool {
		_, err := os.Stat(older)
		return os.IsNotExist(err)
	}, autoRemovalTimeout, pollInterval)
	assert.True(t, removed, "partly read file %s was not removed", older)
	assert.FileExists(t, newer)
	assert.True(t, agentLogContains(fmt.Sprintf("Resuming partly read file %s until EOF for auto_removal", older)))

	time.Sleep(sleepForFlush)
	end := time.Now()
	err := awsservice.ValidateLogsWithRetry(
		logGroup,
		instanceId,
		&start,
		&end,
		cwPropagationAttempts,
		cwPropagationInterval,
		assertIndexedLines("resume-older", resumeFirstBatch+resumeSecondBatch),
		assertIndexedLines("resume-newer", resumeNewerLines),
	)
	assert.NoError(t, err)
}

func autoRemovalInstanceId() string {
	instanceId := environment.GetEnvironmentMetaData().InstanceId
	if instanceId == "" {
		instanceId = awsservice.GetInstanceId()
	}
	return instanceId
}

func startAutoRemovalAgent(t *testing.T, configPath string) {
	t.Helper()
	common.DeleteFile(common.AgentLogFile)
	common.TouchFile(common.AgentLogFile)
	common.CopyFile(configPath, configOutputPath)
	require.NoError(t, common.StartAgent(configOutputPath, true, false))
}

func resetAutoRemovalFiles(pattern string) {
	paths, _ := filepath.Glob(pattern + "*")
	for _, p := range paths {
		_ = os.Remove(p)
	}
	stateName := strings.ReplaceAll(pattern, "/", "_")
	_, _ = common.RunCommand(fmt.Sprintf("sudo sh -c 'rm -f %s/%s*'", agentStateDir, stateName))
}

func createLogFile(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	require.NoError(t, err)
	return f
}

func createNewerLogFile(t *testing.T, path, prefix string) os.FileInfo {
	t.Helper()
	f := createLogFile(t, path)
	writeIndexedLines(t, f, prefix, 0, 10)
	require.NoError(t, f.Close())
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info
}

func writeIndexedLines(t *testing.T, f *os.File, prefix string, from, count int) {
	t.Helper()
	w := bufio.NewWriter(f)
	for i := from; i < from+count; i++ {
		_, err := fmt.Fprintf(w, "%s #%d %s\n", prefix, i, time.Now().Format(time.StampMilli))
		require.NoError(t, err)
	}
	require.NoError(t, w.Flush())
}

func writeBytes(t *testing.T, f *os.File, prefix string, size int) {
	t.Helper()
	w := bufio.NewWriterSize(f, 1<<20)
	padding := strings.Repeat("x", logLinePadding)
	for i, written := 0, 0; written < size; i++ {
		n, err := fmt.Fprintf(w, "%s bulk #%d %s\n", prefix, i, padding)
		require.NoError(t, err)
		written += n
	}
	require.NoError(t, w.Flush())
	require.NoError(t, f.Sync())
}

func setModTime(t *testing.T, path string, mtime time.Time) {
	t.Helper()
	require.NoError(t, os.Chtimes(path, mtime, mtime))
}

func waitFor(cond func() bool, timeout, interval time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(interval)
	}
}

// agentOpenFiles returns the targets of the file descriptors held by the agent processes.
func agentOpenFiles(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pid=", "-o", "args=").Output()
	require.NoError(t, err)
	var targets []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || filepath.Base(fields[1]) != agentBinaryName {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		fds, err := exec.Command("sudo", "ls", "-l", fmt.Sprintf("/proc/%d/fd", pid)).Output()
		if err != nil {
			continue
		}
		for _, fd := range strings.Split(string(fds), "\n") {
			if _, target, ok := strings.Cut(fd, " -> "); ok {
				targets = append(targets, target)
			}
		}
	}
	return targets
}

func agentHolds(t *testing.T, path string) bool {
	for _, target := range agentOpenFiles(t) {
		if target == path {
			return true
		}
	}
	return false
}

func agentHoldsDeleted(t *testing.T, path string) bool {
	for _, target := range agentOpenFiles(t) {
		if target == path+deletedSuffix {
			return true
		}
	}
	return false
}

func agentLogContains(s string) bool {
	content, err := os.ReadFile(common.AgentLogFile)
	return err == nil && strings.Contains(string(content), s)
}

func freeBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var st syscall.Statfs_t
	require.NoError(t, syscall.Statfs(dir, &st))
	return int64(st.Bavail) * st.Bsize
}

// assertIndexedLines checks that every line from writeIndexedLines with the prefix was
// published at least once.
func assertIndexedLines(prefix string, count int) awsservice.LogEventsValidator {
	re := regexp.MustCompile("^" + regexp.QuoteMeta(prefix) + ` #(\d+) `)
	return func(events []types.OutputLogEvent) error {
		seen := make(map[int]struct{}, count)
		for _, event := range events {
			if event.Message == nil {
				continue
			}
			if m := re.FindStringSubmatch(*event.Message); m != nil {
				i, _ := strconv.Atoi(m[1])
				seen[i] = struct{}{}
			}
		}
		var missing []int
		for i := 0; i < count; i++ {
			if _, ok := seen[i]; !ok {
				missing = append(missing, i)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("%d of %d %q lines missing, first missing #%d", len(missing), count, prefix, missing[0])
		}
		return nil
	}
}
