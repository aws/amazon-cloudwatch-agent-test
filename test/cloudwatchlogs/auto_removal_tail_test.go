// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package cloudwatchlogs

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
	"github.com/aws/amazon-cloudwatch-agent-test/util/common"
)

const (
	// Distinct glob and stream so this test does not interfere with the other
	// auto_removal tests in this package.
	autoRemovalTailGlob       = "/tmp/cwagent_autoremoval_tail.log."
	autoRemovalTailStreamSfx  = "AutoRemovalTail"
	configPathAutoRemovalTail = "resources/config_auto_removal_tail.json"

	// Writer shape. See the race explanation on TestAutoRemovalTailNoLossDuringRotation.
	autoRemovalTailRate     = 6000 // lines per second
	autoRemovalTailDuration = 120 * time.Second
	autoRemovalTailSwitch   = 3 * time.Second // plus a random 0-1s offset per switch
	autoRemovalTailLineSize = 200             // bytes per line

	autoRemovalTailAttempts = 4
	autoRemovalTailInterval = 20 * time.Second
	autoRemovalTailTicksSec = 200 // write pacing granularity (5ms ticks)

	autoRemovalTailLastSeqTimeout = 3 * time.Minute
	autoRemovalTailLastSeqPoll    = 5 * time.Second
)

// seqFileRange records the contiguous sequence numbers written to one file, so a
// gap can be reported against the file switch that produced it.
type seqFileRange struct {
	index    int
	path     string
	firstSeq int
	lastSeq  int // inclusive, -1 when the file got no lines
}

// TestAutoRemovalTailNoLossDuringRotation reproduces the loss fixed by
// https://github.com/aws/amazon-cloudwatch-agent/pull/2433. With auto_removal
// on, the plugin's 1s discovery finds a newer file matching the glob and calls
// StopAtEOF on the old tailer. An unfixed tailer sitting at EOF between its
// 250ms polls exits without a final read, so lines appended since the last poll
// are lost before auto_removal deletes the file. The writer keeps appending to
// the current file right up to each switch and switches at random sub-second
// offsets, so the switch is not phase-locked to discovery or the poll. The test
// then asserts that every sequence number from the first to the last arrived.
func TestAutoRemovalTailNoLossDuringRotation(t *testing.T) {
	instanceId := autoRemovalTailInstanceId()
	logGroup := instanceId
	logStream := instanceId + autoRemovalTailStreamSfx

	defer autoRemovalTailCleanup(logGroup, logStream)
	autoRemovalTailCleanup(logGroup, logStream)

	start := time.Now()
	common.StartAgent(configPathAutoRemovalTail, true, false)
	defer common.StopAgent()
	// Let the agent discover and open the first file before heavy writing.
	time.Sleep(sleepForFlush)

	ranges, total := writeRotatingSeqLogs(t)
	t.Logf("wrote %d lines across %d files", total, len(ranges))
	require.Greater(t, total, 0)

	require.NoError(t, waitForLastSeq(logGroup, logStream, total-1))
	end := time.Now()

	err := awsservice.ValidateLogsWithRetry(
		logGroup,
		logStream,
		&start,
		&end,
		autoRemovalTailAttempts,
		autoRemovalTailInterval,
		assertNoSeqGaps(total, ranges),
	)
	assert.NoError(t, err)
}

// writeRotatingSeqLogs writes sequence-numbered lines at a paced rate, switching
// to a new file matching the glob every autoRemovalTailSwitch plus a random
// sub-second offset. Lines are written with unbuffered os.File writes so each is
// on disk immediately, keeping data flowing right up to every switch.
func writeRotatingSeqLogs(t *testing.T) ([]seqFileRange, int) {
	t.Helper()
	seed := time.Now().UnixNano()
	t.Logf("switch jitter seed %d", seed)
	rng := rand.New(rand.NewSource(seed))

	tick := time.Second / autoRemovalTailTicksSec
	linesPerTick := autoRemovalTailRate / autoRemovalTailTicksSec
	padLen := autoRemovalTailLineSize - len("seq=0000000000 file=0000 \n")
	if padLen < 0 {
		padLen = 0
	}
	pad := strings.Repeat("x", padLen)

	openFile := func(idx int) (*os.File, string) {
		path := fmt.Sprintf("%s%d", autoRemovalTailGlob, idx)
		f, err := os.Create(path)
		require.NoError(t, err)
		return f, path
	}

	fileIdx := 0
	cur, curPath := openFile(fileIdx)
	ranges := []seqFileRange{{index: 0, path: curPath, firstSeq: 0, lastSeq: -1}}
	nextSwitch := time.Now().Add(autoRemovalTailSwitch + time.Duration(rng.Intn(1000))*time.Millisecond)

	seq := 0
	wall := time.Now()
	deadline := wall.Add(autoRemovalTailDuration)
	for tickIdx := 0; time.Now().Before(deadline); tickIdx++ {
		if target := wall.Add(time.Duration(tickIdx) * tick); time.Until(target) > 0 {
			time.Sleep(time.Until(target))
		}
		if time.Now().After(nextSwitch) {
			_ = cur.Close()
			fileIdx++
			cur, curPath = openFile(fileIdx)
			ranges = append(ranges, seqFileRange{index: fileIdx, path: curPath, firstSeq: seq, lastSeq: -1})
			nextSwitch = time.Now().Add(autoRemovalTailSwitch + time.Duration(rng.Intn(1000))*time.Millisecond)
		}
		for i := 0; i < linesPerTick; i++ {
			_, err := cur.WriteString(fmt.Sprintf("seq=%010d file=%04d %s\n", seq, fileIdx, pad))
			require.NoError(t, err, "write at seq %d", seq)
			ranges[len(ranges)-1].lastSeq = seq
			seq++
		}
	}
	_ = cur.Close()
	return ranges, seq
}

// waitForLastSeq polls the newest events in the stream until lastSeq arrives.
func waitForLastSeq(logGroup, logStream string, lastSeq int) error {
	deadline := time.Now().Add(autoRemovalTailLastSeqTimeout)
	for {
		out, err := awsservice.CwlClient.GetLogEvents(context.Background(), &cloudwatchlogs.GetLogEventsInput{
			LogGroupName:  aws.String(logGroup),
			LogStreamName: aws.String(logStream),
			StartFromHead: aws.Bool(false),
			Limit:         aws.Int32(100),
		})
		if err == nil {
			for _, e := range out.Events {
				if e.Message == nil {
					continue
				}
				if seq, ok := parseSeqNum(*e.Message); ok && seq >= lastSeq {
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("seq %d not in %s/%s after %s (last error: %v)", lastSeq, logGroup, logStream, autoRemovalTailLastSeqTimeout, err)
		}
		time.Sleep(autoRemovalTailLastSeqPoll)
	}
}

// assertNoSeqGaps requires every sequence number in [0, total) to be present.
// Duplicates are tolerated. Missing numbers are reported as contiguous ranges
// grouped by the file that wrote them. A gap that ends at the last line of a
// rotated file is the auto_removal switch loss; any other gap is reported apart.
func assertNoSeqGaps(total int, ranges []seqFileRange) awsservice.LogEventsValidator {
	return func(events []types.OutputLogEvent) error {
		seen := make([]bool, total)
		for _, e := range events {
			if e.Message == nil {
				continue
			}
			if seq, ok := parseSeqNum(*e.Message); ok && seq >= 0 && seq < total {
				seen[seq] = true
			}
		}

		var b strings.Builder
		missingTotal, filesWithGaps, switchGaps, otherGaps := 0, 0, 0, 0
		for i, r := range ranges {
			if r.lastSeq < r.firstSeq {
				continue
			}
			rotated := i < len(ranges)-1
			runStart, fileMissing := -1, 0
			var runs []string
			flush := func(end int) {
				if runStart >= 0 {
					kind := "other"
					if rotated && end == r.lastSeq {
						kind = "end of file"
						switchGaps++
					} else {
						otherGaps++
					}
					runs = append(runs, fmt.Sprintf("%d-%d (%s)", runStart, end, kind))
					runStart = -1
				}
			}
			for s := r.firstSeq; s <= r.lastSeq; s++ {
				if seen[s] {
					flush(s - 1)
					continue
				}
				if runStart < 0 {
					runStart = s
				}
				fileMissing++
			}
			flush(r.lastSeq)
			if fileMissing > 0 {
				filesWithGaps++
				missingTotal += fileMissing
				if filesWithGaps <= 10 {
					fmt.Fprintf(&b, "\n  file %d (%s): missing %d lines in seq ranges %s",
						r.index, r.path, fileMissing, strings.Join(runs, ", "))
				}
			}
		}
		if missingTotal == 0 {
			return nil
		}
		return fmt.Errorf("missing %d lines across %d of %d files: %d gaps at the end of a rotated file (auto_removal switch), %d other gaps:%s",
			missingTotal, filesWithGaps, len(ranges), switchGaps, otherGaps, b.String())
	}
}

func parseSeqNum(msg string) (int, bool) {
	for _, f := range strings.Fields(msg) {
		if strings.HasPrefix(f, "seq=") {
			n, err := strconv.Atoi(strings.TrimPrefix(f, "seq="))
			if err != nil {
				return 0, false
			}
			return n, true
		}
	}
	return 0, false
}

func autoRemovalTailInstanceId() string {
	instanceId := environment.GetEnvironmentMetaData().InstanceId
	if instanceId == "" {
		instanceId = awsservice.GetInstanceId()
	}
	return instanceId
}

func autoRemovalTailCleanup(logGroup, logStream string) {
	awsservice.DeleteLogGroupAndStream(logGroup, logStream)
	paths, _ := filepath.Glob(autoRemovalTailGlob + "*")
	for _, p := range paths {
		_ = os.Remove(p)
	}
}
