// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package profiles

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/test/status"
)

func TestBuildAttributeCapPayload(t *testing.T) {
	payload := buildAttributeCapPayload("svc", "i-0", capExtraAttributes)
	var req struct {
		ResourceProfiles []struct {
			Resource struct {
				Attributes []resourceAttr `json:"attributes"`
			} `json:"resource"`
			ScopeProfiles []struct {
				Profiles []struct {
					AttributeIndices []int `json:"attributeIndices"`
				} `json:"profiles"`
			} `json:"scopeProfiles"`
		} `json:"resourceProfiles"`
		Dictionary struct {
			StringTable    []string `json:"stringTable"`
			AttributeTable []struct {
				KeyStrindex int `json:"keyStrindex"`
				Value       struct {
					StringValue string `json:"stringValue"`
				} `json:"value"`
			} `json:"attributeTable"`
		} `json:"dictionary"`
	}
	for _, key := range []string{`"attributeTable":`, `"attributeIndices":`, `"keyStrindex":`} {
		require.Contains(t, string(payload), key, "the agent's OTLP JSON reader matches keys exactly")
	}
	require.NoError(t, json.Unmarshal(payload, &req))
	require.Len(t, req.ResourceProfiles, 2, "the request has to mix a valid and an oversized profile")
	require.Len(t, req.ResourceProfiles[0].Resource.Attributes, 2)
	require.Equal(t, 1, strings.Count(string(payload), `"attributeIndices":`), "only the oversized profile has profile attributes")
	require.Empty(t, req.ResourceProfiles[0].ScopeProfiles[0].Profiles[0].AttributeIndices)

	oversized := req.ResourceProfiles[1]
	require.Len(t, oversized.Resource.Attributes, 2, "the extra attributes must not be on the resource")
	require.Equal(t, serviceNameKey, oversized.Resource.Attributes[0].Key)
	indices := oversized.ScopeProfiles[0].Profiles[0].AttributeIndices
	require.Len(t, indices, capExtraAttributes)
	require.Greater(t, len(oversized.Resource.Attributes)+len(indices), 150)

	require.Len(t, req.Dictionary.AttributeTable, capExtraAttributes+1)
	require.Zero(t, req.Dictionary.AttributeTable[0], "attribute_table[0] must be the empty entry")
	keys := map[string]bool{}
	for _, idx := range indices {
		kv := req.Dictionary.AttributeTable[idx]
		keys[req.Dictionary.StringTable[kv.KeyStrindex]] = true
		require.Equal(t, "x", kv.Value.StringValue)
	}
	require.Len(t, keys, capExtraAttributes)
	require.True(t, keys["integ.test.attr.000"] && keys["integ.test.attr.159"])
	require.Equal(t, payloadStringTable, req.Dictionary.StringTable[:len(payloadStringTable)])
}

func TestParseAgentProcess(t *testing.T) {
	p := parseAgentProcess("MainPID=1234\nNRestarts=0\nActiveState=active\n")
	require.Equal(t, agentProcess{mainPID: "1234", restarts: "0", activeState: "active"}, p)
}

// fakeSystemctl behaves like `systemctl show` for a unit with MainPID 1234. With oldSystemd it acts like
// AL2's systemd 219: no NRestarts property (exit 1, printing only the known properties) and no --value flag.
func fakeSystemctl(t *testing.T, oldSystemd bool) {
	t.Helper()
	orig := runCommand
	t.Cleanup(func() { runCommand = orig })
	runCommand = func(cmd string) (string, error) {
		if oldSystemd && strings.Contains(cmd, "--value") {
			return "", errors.New("exit status 1: systemctl: unrecognized option '--value'")
		}
		var out []string
		for _, prop := range []string{"MainPID=1234", "NRestarts=0", "ActiveState=active"} {
			name, _, _ := strings.Cut(prop, "=")
			if !strings.Contains(cmd, "-p "+name) || (oldSystemd && name == "NRestarts") {
				continue
			}
			out = append(out, prop)
		}
		if oldSystemd && strings.Contains(cmd, "-p NRestarts") {
			return strings.Join(out, "\n"), errors.New("exit status 1")
		}
		return strings.Join(out, "\n"), nil
	}
}

func TestReadAgentProcess(t *testing.T) {
	t.Run("systemd with NRestarts", func(t *testing.T) {
		fakeSystemctl(t, false)
		p, err := readAgentProcess()
		require.NoError(t, err)
		require.Equal(t, agentProcess{mainPID: "1234", restarts: "0", activeState: "active"}, p)
	})
	t.Run("AL2 systemd without NRestarts", func(t *testing.T) {
		fakeSystemctl(t, true)
		p, err := readAgentProcess()
		require.NoError(t, err)
		require.Equal(t, agentProcess{mainPID: "1234", activeState: "active"}, p)
	})
}

func TestAgentPIDOnAL2(t *testing.T) {
	fakeSystemctl(t, true)
	require.Equal(t, "1234", agentPID(), "the main PID must be readable without systemctl --value")
}

func TestCheckAgentStaysUp(t *testing.T) {
	up := agentProcess{mainPID: "1234", restarts: "0", activeState: "active"}
	al2 := agentProcess{mainPID: "1234", activeState: "active"}
	cases := []struct {
		name          string
		before, after agentProcess
		wantOK        bool
		wantReason    string
	}{
		{"unchanged with NRestarts", up, up, true, ""},
		{"unchanged on AL2", al2, al2, true, ""},
		{"restarted on AL2", al2, agentProcess{mainPID: "5678", activeState: "active"}, false, "main PID changed"},
		{"restart counted", up, agentProcess{mainPID: "1234", restarts: "1", activeState: "active"}, false, "restart count changed"},
		{"unit not active", up, agentProcess{mainPID: "0", restarts: "0", activeState: "failed"}, false, `"failed"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := (&ProfilesAttributeCapTestRunner{done: true, before: c.before, after: c.after}).checkAgentStaysUp()
			if c.wantOK {
				require.Equal(t, status.SUCCESSFUL, r.Status, "%v", r.Reason)
				return
			}
			require.Equal(t, status.FAILED, r.Status)
			require.ErrorContains(t, r.Reason, c.wantReason)
		})
	}
}

func TestCheckPartialSuccessSurfaced(t *testing.T) {
	ok := checkPartialSuccessSurfaced([]string{
		`W! {"caller":"otlphttpexporter/otlp.go:455","msg":"Partial success response","otelcol.component.id":"otlp_http/profiles","dropped_samples":1}`,
	}, nil)
	require.Equal(t, status.SUCCESSFUL, ok.Status)

	failed := checkPartialSuccessSurfaced([]string{`E! Exporting failed. Dropping data. otlp_http/profiles 404`}, nil)
	require.Equal(t, status.FAILED, failed.Status)
	require.ErrorContains(t, failed.Reason, "export failed before the backend")

	silent := checkPartialSuccessSurfaced(nil, nil)
	require.ErrorContains(t, silent.Reason, "not visible in the agent log")

	unreadable := checkPartialSuccessSurfaced(nil, errors.New("no log"))
	require.ErrorContains(t, unreadable.Reason, "no log")
}

const trimmedLogLine = `W! {"msg":"dropped attributes to meet limit","otelcol.component.id":"awsattributelimit/opentelemetry_profiles","otelcol.pipeline.id":"profiles/otlp","profile":"samples","dropped":25,"limit":150}`

func TestCheckOversizedProfile(t *testing.T) {
	delivered := &ProfilesAttributeCapTestRunner{done: true,
		baseline: exporterCounts{sent: 2, found: true}, afterMixed: exporterCounts{sent: 4, found: true}}

	fakeTranslatedConfig(t, limitedTranslatedConfig, nil)
	c := delivered.checkOversizedProfile([]string{trimmedLogLine}, nil)
	require.Equal(t, levelMust, c.level)
	require.Equal(t, "ProfilesCap_DeliveredTrimmed", c.Name)
	require.Equal(t, status.SUCCESSFUL, c.Status, "%v", c.Reason)

	fakeTranslatedConfig(t, goodTranslatedConfig, nil)
	c = delivered.checkOversizedProfile([]string{trimmedLogLine}, nil)
	require.Equal(t, levelShould, c.level, "an agent without the limiter keeps the partial success expectation")
	require.Equal(t, "ProfilesCap_PartialSuccessSurfaced", c.Name)

	fakeTranslatedConfig(t, "", errors.New("no config"))
	c = delivered.checkOversizedProfile(nil, nil)
	require.Equal(t, levelMust, c.level)
	require.ErrorContains(t, c.Reason, "no config")
}

func TestCheckDeliveredTrimmed(t *testing.T) {
	partialSuccess := `W! {"msg":"Partial success response","otelcol.component.id":"otlp_http/profiles","dropped_samples":1}`
	forcePruned := `E! {"msg":"all tiers exhausted, force-pruned protected attributes to meet limit","otelcol.component.id":"awsattributelimit/opentelemetry_profiles"}`
	sent := func(baseline, afterMixed float64) *ProfilesAttributeCapTestRunner {
		return &ProfilesAttributeCapTestRunner{done: true,
			baseline: exporterCounts{sent: baseline, found: true}, afterMixed: exporterCounts{sent: afterMixed, found: true}}
	}
	failedSend := sent(2, 3)
	failedSend.afterMixed.sendFailed = 1
	unreadCounters := sent(2, 4)
	unreadCounters.countersErr = errors.New("no self telemetry")

	cases := []struct {
		name       string
		runner     *ProfilesAttributeCapTestRunner
		lines      []string
		logErr     error
		wantReason string
	}{
		{"delivered trimmed", sent(2, 4), []string{trimmedLogLine}, nil, ""},
		{"not trimmed", sent(2, 4), nil, nil, "does not show the oversized profile being trimmed"},
		{"rejected by the backend", sent(2, 4), []string{trimmedLogLine, partialSuccess}, nil, "Partial success response"},
		{"protected attributes removed", sent(2, 4), []string{forcePruned}, nil, "force-pruned"},
		{"send failed", failedSend, []string{trimmedLogLine}, nil, "1 send failures for the mixed request"},
		{"not sent", sent(2, 3), []string{trimmedLogLine}, nil, "sent counter rose by 1"},
		{"counters unreadable", unreadCounters, []string{trimmedLogLine}, nil, "no self telemetry"},
		{"log unreadable", sent(2, 4), nil, errors.New("no log"), "no log"},
		{"sequence unfinished", &ProfilesAttributeCapTestRunner{}, []string{trimmedLogLine}, nil, "did not finish"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := c.runner.checkDeliveredTrimmed(c.lines, c.logErr)
			if c.wantReason == "" {
				require.Equal(t, status.SUCCESSFUL, r.Status, "%v", r.Reason)
				return
			}
			require.Equal(t, status.FAILED, r.Status)
			require.ErrorContains(t, r.Reason, c.wantReason)
		})
	}
}
