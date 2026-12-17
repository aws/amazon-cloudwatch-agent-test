// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package profiles

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/amazon-cloudwatch-agent-test/test/status"
)

const halfSetPayloadTick = 2

var halfSetOriginalPayloadFields = []struct{ key, value string }{
	{"originalPayloadFormat", "jfr"},
	{"originalPayload", "AA=="},
}

func buildHalfSetOriginalPayload(serviceName, instanceID, key, value string) []byte {
	var payload map[string]any
	if err := json.Unmarshal(buildProfilesPayload(serviceName, instanceID), &payload); err != nil {
		panic(err)
	}
	resource := payload["resourceProfiles"].([]any)[0].(map[string]any)
	scope := resource["scopeProfiles"].([]any)[0].(map[string]any)
	scope["profiles"].([]any)[0].(map[string]any)[key] = value
	out, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return out
}

func originalPayloadDroppedResult(expected bool, configErr, sendErr, countsErr error, counts exporterCounts, pushAccepted int, logLines []string, logErr error) status.TestResult {
	r := status.TestResult{Name: "Profiles_OriginalPayloadDropped", Status: status.FAILED}
	problems := profilesExportProblems(logLines)
	switch {
	case configErr != nil:
		r.Reason = configErr
	case !expected:
		r.Status = status.SUCCESSFUL
		r.Reason = fmt.Errorf("skipped: %s has no %s processor", profilesPipelineID, dropOriginalPayloadProcessorType)
	case sendErr != nil:
		r.Reason = fmt.Errorf("receiver did not accept the profiles with only one of original_payload and original_payload_format set: %w", sendErr)
	case countsErr != nil:
		r.Reason = countsErr
	case logErr != nil:
		r.Reason = logErr
	case counts.sendFailed > 0:
		r.Reason = fmt.Errorf("%s: %.0f profile samples failed to send", profilesExporterID, counts.sendFailed)
	case counts.sent < float64(pushAccepted+len(halfSetOriginalPayloadFields)):
		r.Reason = fmt.Errorf("%s sent %.0f profile samples, fewer than the %d regular payloads plus the %d with only one of original_payload and original_payload_format set",
			profilesExporterID, counts.sent, pushAccepted, len(halfSetOriginalPayloadFields))
	case len(problems) > 0:
		r.Reason = fmt.Errorf("agent log shows profiles export problems:\n%s", strings.Join(problems, "\n"))
	default:
		r.Status = status.SUCCESSFUL
	}
	return r
}
