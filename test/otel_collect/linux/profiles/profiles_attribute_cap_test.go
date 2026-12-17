// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package profiles

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/test/status"
	"github.com/aws/amazon-cloudwatch-agent-test/test/test_runner"
	"github.com/aws/amazon-cloudwatch-agent-test/util/common"
)

const (
	capRuntime = 3 * time.Minute

	capExtraAttributes = 160

	capPushInterval = 12 * time.Second

	capWarmupPushes     = 2
	capSubsequentPushes = 3

	capMixedRequestSamples = 2

	attributesTrimmedLogText = "dropped attributes to meet limit"
)

type checkLevel string

const (
	levelMust   checkLevel = "MUST"
	levelShould checkLevel = "SHOULD"
)

type capCheck struct {
	status.TestResult
	level checkLevel
}

type ProfilesAttributeCapTestRunner struct {
	test_runner.BaseTestRunner
	env *environment.MetaData

	mu   sync.Mutex
	done bool

	warmupErrs []string

	mixedErr error

	subsequentErrs     []string
	subsequentAccepted int

	baseline, afterMixed, final exporterCounts
	countersErr                 error

	before, after agentProcess
	processErr    error

	checks []capCheck
}

var _ test_runner.ITestRunner = (*ProfilesAttributeCapTestRunner)(nil)

func (t *ProfilesAttributeCapTestRunner) GetTestName() string {
	return "OtelCollectProfilesAttributeCap"
}
func (t *ProfilesAttributeCapTestRunner) GetAgentRunDuration() time.Duration { return capRuntime }
func (t *ProfilesAttributeCapTestRunner) GetAgentConfigFileName() string {
	return "profiles_config.json"
}
func (t *ProfilesAttributeCapTestRunner) GetMeasuredMetrics() []string { return nil }

func (t *ProfilesAttributeCapTestRunner) SetupBeforeAgentRun() error {
	resetAgentLog()
	return t.SetUpConfig()
}

func (t *ProfilesAttributeCapTestRunner) SetupAfterAgentRun() error {
	go t.run()
	return nil
}

func (t *ProfilesAttributeCapTestRunner) run() {
	var (
		warmupErrs, subsequentErrs []string
		mixedErr, countersErr      error
		baseline, afterMixed       exporterCounts
		final                      exporterCounts
		before, after              agentProcess
		processErr                 error
		accepted                   int
	)
	defer func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.warmupErrs, t.mixedErr = warmupErrs, mixedErr
		t.subsequentErrs, t.subsequentAccepted = subsequentErrs, accepted
		t.baseline, t.afterMixed, t.final, t.countersErr = baseline, afterMixed, final, countersErr
		t.before, t.after, t.processErr = before, after, processErr
		t.done = true
	}()
	keepFirst := func(dst *error, err error) {
		if *dst == nil {
			*dst = err
		}
	}

	if err := common.WaitForTCPPort(otlpHTTPAddr, 90*time.Second); err != nil {
		mixedErr = fmt.Errorf("OTLP HTTP port never became ready: %w", err)
		return
	}

	validName := fmt.Sprintf("%s-cap-valid-%d", profilesService, time.Now().Unix())
	for i := 0; i < capWarmupPushes; i++ {
		if err := postProfiles(buildProfilesPayload(validName, t.env.InstanceId)); err != nil {
			warmupErrs = append(warmupErrs, err.Error())
		}
		time.Sleep(capPushInterval)
	}
	var err error
	baseline, err = t.readCounters()
	keepFirst(&countersErr, err)
	before, err = readAgentProcess()
	keepFirst(&processErr, err)

	mixedErr = postProfiles(buildAttributeCapPayload(validName, t.env.InstanceId, capExtraAttributes))
	afterMixed, err = t.readCounters()
	keepFirst(&countersErr, err)

	for i := 0; i < capSubsequentPushes; i++ {
		time.Sleep(capPushInterval)
		if err := postProfiles(buildProfilesPayload(validName, t.env.InstanceId)); err != nil {
			subsequentErrs = append(subsequentErrs, err.Error())
			continue
		}
		accepted++
	}
	final, err = t.readCounters()
	keepFirst(&countersErr, err)
	after, err = readAgentProcess()
	keepFirst(&processErr, err)
}

func (t *ProfilesAttributeCapTestRunner) readCounters() (exporterCounts, error) {
	time.Sleep(exportSettleTime)
	return scrapeProfilesExporterCounts()
}

func buildAttributeCapPayload(serviceName, instanceID string, extra int) []byte {
	valid := profileAttrs{resource: []resourceAttr{attr(serviceNameKey, serviceName), attr("instance_id", instanceID)}}
	oversized := profileAttrs{resource: []resourceAttr{attr(serviceNameKey, serviceName+"-oversized"), attr("instance_id", instanceID)}}
	// The extra attributes are profile attributes because the agent's attribute limiter can always drop
	// those. With the extras on the resource it has to remove resource attributes, service.name among them.
	for i := 0; i < extra; i++ {
		oversized.profile = append(oversized.profile, attr(fmt.Sprintf("integ.test.attr.%03d", i), "x"))
	}
	return buildProfileAttrsPayload(valid, oversized)
}

func (t *ProfilesAttributeCapTestRunner) Validate() status.TestGroupResult {
	checks := t.capChecks()
	results := make([]status.TestResult, 0, len(checks))
	for _, c := range checks {
		log.Printf("[ProfilesCap] check %s (%s): %s %v", c.Name, c.level, c.Status, reasonText(c.TestResult))
		results = append(results, c.TestResult)
	}
	t.mu.Lock()
	t.checks = checks
	t.mu.Unlock()
	return status.TestGroupResult{Name: t.GetTestName(), TestResults: results}
}

func (t *ProfilesAttributeCapTestRunner) capChecks() []capCheck {
	t.mu.Lock()
	defer t.mu.Unlock()

	logLines, logErr := profilesLogLines()
	checks := []capCheck{
		{t.checkMixedAccepted(), levelMust},
		{t.checkAgentStaysUp(), levelMust},
		{t.checkSubsequentDelivery(), levelMust},
		t.checkOversizedProfile(logLines, logErr),
	}
	if t.countersErr == nil && t.done {
		log.Printf("[ProfilesCap] counters sent/failed: baseline %.0f/%.0f, after mixed %.0f/%.0f, final %.0f/%.0f",
			t.baseline.sent, t.baseline.sendFailed, t.afterMixed.sent, t.afterMixed.sendFailed, t.final.sent, t.final.sendFailed)
	}
	return checks
}

func (t *ProfilesAttributeCapTestRunner) checkMixedAccepted() status.TestResult {
	r := status.TestResult{Name: "ProfilesCap_MixedBatchAccepted", Status: status.FAILED}
	switch {
	case !t.done:
		r.Reason = fmt.Errorf("push sequence did not finish before the agent stopped")
	case len(t.warmupErrs) > 0:
		r.Reason = fmt.Errorf("warm-up pushes failed: %s", strings.Join(t.warmupErrs, "; "))
	case t.mixedErr != nil:
		r.Reason = fmt.Errorf("receiver did not accept the mixed request: %w", t.mixedErr)
	default:
		r.Status = status.SUCCESSFUL
	}
	return r
}

func (t *ProfilesAttributeCapTestRunner) checkAgentStaysUp() status.TestResult {
	r := status.TestResult{Name: "ProfilesCap_AgentStaysUp", Status: status.FAILED}
	switch {
	case !t.done:
		r.Reason = fmt.Errorf("push sequence did not finish before the agent stopped")
	case t.processErr != nil:
		r.Reason = t.processErr
	case t.after.activeState != "active":
		r.Reason = fmt.Errorf("agent unit is %q after the oversized push", t.after.activeState)
	case t.before.mainPID == "" || t.before.mainPID == "0" || t.before.mainPID != t.after.mainPID:
		r.Reason = fmt.Errorf("agent main PID changed from %q to %q: it crashed or restarted", t.before.mainPID, t.after.mainPID)
	case t.before.restarts != "" && t.after.restarts != "" && t.before.restarts != t.after.restarts:
		r.Reason = fmt.Errorf("agent restart count changed from %s to %s", t.before.restarts, t.after.restarts)
	default:
		r.Status = status.SUCCESSFUL
	}
	return r
}

func (t *ProfilesAttributeCapTestRunner) checkSubsequentDelivery() status.TestResult {
	r := status.TestResult{Name: "ProfilesCap_SubsequentDelivery", Status: status.FAILED}
	switch {
	case !t.done:
		r.Reason = fmt.Errorf("push sequence did not finish before the agent stopped")
	case len(t.subsequentErrs) > 0:
		r.Reason = fmt.Errorf("receiver rejected pushes after the mixed request: %s", strings.Join(t.subsequentErrs, "; "))
	case t.countersErr != nil:
		r.Reason = fmt.Errorf("reading exporter self telemetry: %w", t.countersErr)
	case !t.final.found:
		r.Reason = fmt.Errorf("self telemetry has no %s series for %s", sentProfileSamplesMetric, profilesExporterID)
	case t.final.sendFailed > t.afterMixed.sendFailed:
		r.Reason = fmt.Errorf("%s: %.0f new send failures after the mixed request (afterMixed %.0f -> final %.0f, sent %.0f)",
			profilesExporterID, t.final.sendFailed-t.afterMixed.sendFailed, t.afterMixed.sendFailed, t.final.sendFailed, t.final.sent)
	case t.final.sent <= t.afterMixed.sent:
		r.Reason = fmt.Errorf("sent counter did not rise after the mixed request (%.0f -> %.0f, %d pushes accepted)", t.afterMixed.sent, t.final.sent, t.subsequentAccepted)
	default:
		r.Status = status.SUCCESSFUL
	}
	return r
}

// An agent without the attribute limiter in its profiles pipeline exports the oversized profile as it
// is and the backend rejects it, so trimmed delivery is required only from an agent that has the limiter.
func (t *ProfilesAttributeCapTestRunner) checkOversizedProfile(lines []string, logErr error) capCheck {
	limited, err := profilesPipelineHasProcessor(attributeLimitProcessorType)
	switch {
	case err != nil:
		return capCheck{status.TestResult{Name: "ProfilesCap_DeliveredTrimmed", Status: status.FAILED, Reason: err}, levelMust}
	case limited:
		return capCheck{t.checkDeliveredTrimmed(lines, logErr), levelMust}
	default:
		return capCheck{checkPartialSuccessSurfaced(lines, logErr), levelShould}
	}
}

func (t *ProfilesAttributeCapTestRunner) checkDeliveredTrimmed(lines []string, logErr error) status.TestResult {
	r := status.TestResult{Name: "ProfilesCap_DeliveredTrimmed", Status: status.FAILED}
	var trimmed bool
	for _, line := range lines {
		trimmed = trimmed || strings.Contains(line, attributesTrimmedLogText)
	}
	problems := profilesExportProblems(lines)
	switch {
	case !t.done:
		r.Reason = fmt.Errorf("push sequence did not finish before the agent stopped")
	case t.countersErr != nil:
		r.Reason = fmt.Errorf("reading exporter self telemetry: %w", t.countersErr)
	case logErr != nil:
		r.Reason = logErr
	case t.afterMixed.sendFailed > t.baseline.sendFailed:
		r.Reason = fmt.Errorf("%s: %.0f send failures for the mixed request (baseline %.0f -> afterMixed %.0f)",
			profilesExporterID, t.afterMixed.sendFailed-t.baseline.sendFailed, t.baseline.sendFailed, t.afterMixed.sendFailed)
	case t.afterMixed.sent < t.baseline.sent+capMixedRequestSamples:
		r.Reason = fmt.Errorf("sent counter rose by %.0f for the mixed request, want %d (baseline %.0f -> afterMixed %.0f)",
			t.afterMixed.sent-t.baseline.sent, capMixedRequestSamples, t.baseline.sent, t.afterMixed.sent)
	case len(problems) > 0:
		r.Reason = fmt.Errorf("agent log reports profiles export problems:\n%s", strings.Join(problems, "\n"))
	case !trimmed:
		r.Reason = fmt.Errorf("no %q line: the agent log does not show the oversized profile being trimmed", attributesTrimmedLogText)
	default:
		r.Status = status.SUCCESSFUL
	}
	return r
}

func checkPartialSuccessSurfaced(lines []string, logErr error) status.TestResult {
	r := status.TestResult{Name: "ProfilesCap_PartialSuccessSurfaced", Status: status.FAILED}
	if logErr != nil {
		r.Reason = logErr
		return r
	}
	var exportFailures []string
	for _, line := range lines {
		if strings.Contains(line, partialSuccessLogText) {
			log.Printf("[ProfilesCap] partial success line: %s", line)
			r.Status = status.SUCCESSFUL
			return r
		}
		if strings.Contains(strings.ToLower(line), exportFailedLogText) {
			exportFailures = append(exportFailures, line)
		}
	}
	if len(exportFailures) > 0 {
		r.Reason = fmt.Errorf("no %q line; the export failed before the backend could apply the attribute limit:\n%s",
			partialSuccessLogText, strings.Join(exportFailures, "\n"))
		return r
	}
	r.Reason = fmt.Errorf("no %q line and no export failure: the backend's rejection of the oversized profile is not visible in the agent log", partialSuccessLogText)
	return r
}

func TestProfilesAttributeCap(t *testing.T) {
	env := environment.GetEnvironmentMetaData()
	testRunner := &ProfilesAttributeCapTestRunner{BaseTestRunner: test_runner.BaseTestRunner{}, env: env}
	runner := &test_runner.TestRunner{TestRunner: testRunner}
	runner.Run()

	testRunner.mu.Lock()
	checks := testRunner.checks
	testRunner.mu.Unlock()
	if len(checks) == 0 {
		t.Fatal("the attribute cap runner never validated; see the runner log above")
	}

	var failed []string
	for _, c := range checks {
		if c.Status == status.SUCCESSFUL {
			continue
		}
		if c.level == levelShould {
			t.Logf("SHOULD check %s failed: %v", c.Name, c.Reason)
			continue
		}
		failed = append(failed, fmt.Sprintf("%s: %v", c.Name, c.Reason))
	}
	require.Empty(t, failed, "profiles attribute cap checks failed:\n%s", strings.Join(failed, "\n"))
}
