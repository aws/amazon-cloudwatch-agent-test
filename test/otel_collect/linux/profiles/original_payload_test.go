// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package profiles

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/test/status"
)

func TestBuildHalfSetOriginalPayload(t *testing.T) {
	require.Len(t, halfSetOriginalPayloadFields, 2)
	var keys []string
	for _, f := range halfSetOriginalPayloadFields {
		keys = append(keys, f.key)
	}
	for _, f := range halfSetOriginalPayloadFields {
		t.Run(f.key, func(t *testing.T) {
			payload := buildHalfSetOriginalPayload("svc", "i-0", f.key, f.value)
			require.Contains(t, string(payload), `"`+f.key+`":`, "the agent's OTLP JSON reader matches keys exactly")
			var req struct {
				ResourceProfiles []struct {
					Resource struct {
						Attributes []resourceAttr `json:"attributes"`
					} `json:"resource"`
					ScopeProfiles []struct {
						Profiles []map[string]any `json:"profiles"`
					} `json:"scopeProfiles"`
				} `json:"resourceProfiles"`
			}
			require.NoError(t, json.Unmarshal(payload, &req))
			require.Len(t, req.ResourceProfiles, 1)
			require.Equal(t, []resourceAttr{attr(serviceNameKey, "svc"), attr("instance_id", "i-0")}, req.ResourceProfiles[0].Resource.Attributes)
			profile := req.ResourceProfiles[0].ScopeProfiles[0].Profiles[0]
			require.Equal(t, f.value, profile[f.key])
			for _, other := range keys {
				if other != f.key {
					require.NotContains(t, profile, other, "only one of the two fields may be set")
				}
			}
			require.Contains(t, profile, "profileId")
		})
	}
}

func TestOriginalPayloadDroppedResult(t *testing.T) {
	delivered := exporterCounts{sent: 14, found: true}
	exportFailure := `E! {"msg":"Exporting failed. Dropping data.","otelcol.component.id":"otlp_http/profiles","error":"Permanent error: 400 Bad Request: Profile original_payload_format and original_payload must be set together"}`

	skipped := originalPayloadDroppedResult(false, nil, errors.New("it was never sent"), nil, exporterCounts{}, 12, nil, nil)
	require.Equal(t, status.SUCCESSFUL, skipped.Status)
	require.ErrorContains(t, skipped.Reason, "skipped")

	cases := []struct {
		name                       string
		configErr, sendErr, cntErr error
		counts                     exporterCounts
		lines                      []string
		logErr                     error
		wantReason                 string
	}{
		{"delivered", nil, nil, nil, delivered, []string{"I! profiles exporter started"}, nil, ""},
		{"rejected by the backend", nil, nil, nil, exporterCounts{sent: 12, sendFailed: 1, found: true}, []string{exportFailure}, nil, "1 profile samples failed to send"},
		{"not sent by the exporter", nil, nil, nil, exporterCounts{sent: 12, found: true}, nil, nil, "fewer than the 12 regular payloads plus the 2"},
		{"one of the two not sent", nil, nil, nil, exporterCounts{sent: 13, found: true}, nil, nil, "sent 13 profile samples"},
		{"export problem in the log", nil, nil, nil, delivered, []string{exportFailure}, nil, "must be set together"},
		{"receiver rejected it", nil, errors.New("HTTP 400"), nil, delivered, nil, nil, "HTTP 400"},
		{"config unreadable", errors.New("no config"), nil, nil, delivered, nil, nil, "no config"},
		{"counters unreadable", nil, nil, errors.New("no self telemetry"), delivered, nil, nil, "no self telemetry"},
		{"log unreadable", nil, nil, nil, delivered, nil, errors.New("no log"), "no log"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := originalPayloadDroppedResult(true, c.configErr, c.sendErr, c.cntErr, c.counts, 12, c.lines, c.logErr)
			if c.wantReason == "" {
				require.Equal(t, status.SUCCESSFUL, r.Status, "%v", r.Reason)
				require.NoError(t, r.Reason)
				return
			}
			require.Equal(t, status.FAILED, r.Status)
			require.ErrorContains(t, r.Reason, c.wantReason)
		})
	}
}
