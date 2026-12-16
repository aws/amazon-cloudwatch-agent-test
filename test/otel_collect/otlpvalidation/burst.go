// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otlpvalidation

import (
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"

	"github.com/aws/amazon-cloudwatch-agent-test/test/status"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
)

// BurstSize is the number of log records and of spans a burst sends. It is
// more than the 10,000 the agent used to put in one export request, which the
// CloudWatch Logs endpoint rejected as over 1 MB and the X-Ray endpoint
// rejected as too many spans, dropping the whole request.
const BurstSize = 12000

// burstRequestSize is the number of records or spans per OTLP request to the
// agent. The whole burst reaches the agent within one 30 s batch window.
const burstRequestSize = 1000

// burstSpansPerTrace groups the burst's spans into traces of this many spans.
const burstSpansPerTrace = 10

// BurstMarker returns a marker unique to this run that every record and span
// of a burst carries, so delivery can be counted with a Logs Insights query.
func BurstMarker(prefix, id string) string {
	return fmt.Sprintf("%s_otlp_burst_%s_%d", prefix, id, time.Now().Unix())
}

type otlpValue struct {
	StringValue string `json:"stringValue"`
}

type otlpAttribute struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

func attrs(kv ...string) []otlpAttribute {
	out := make([]otlpAttribute, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, otlpAttribute{Key: kv[i], Value: otlpValue{StringValue: kv[i+1]}})
	}
	return out
}

// SendLogsBurst sends BurstSize log records carrying marker to the agent's
// OTLP HTTP endpoint, routed to logGroup and logStream, and returns how many
// the agent accepted.
func SendLogsBurst(endpoint, serviceName, logGroup, logStream, marker string) int {
	accepted := 0
	for sent := 0; sent < BurstSize; sent += burstRequestSize {
		now := time.Now().UnixNano()
		records := make([]map[string]any, 0, burstRequestSize)
		for i := sent; i < sent+burstRequestSize; i++ {
			records = append(records, map[string]any{
				"timeUnixNano": strconv.FormatInt(now, 10),
				"severityText": "INFO",
				"body":         otlpValue{StringValue: fmt.Sprintf("%s record %05d", marker, i)},
				"attributes":   attrs("burst.marker", marker),
			})
		}
		payload, err := json.Marshal(map[string]any{
			"resourceLogs": []map[string]any{{
				"resource": map[string]any{"attributes": attrs(
					"service.name", serviceName,
					"aws.log.group.name", logGroup,
					"aws.log.stream.name", logStream,
				)},
				"scopeLogs": []map[string]any{{"logRecords": records}},
			}},
		})
		if err != nil {
			log.Printf("failed to build logs burst payload: %v", err)
			return accepted
		}
		if PostOTLP(endpoint, "/v1/logs", payload) {
			accepted += burstRequestSize
		}
	}
	log.Printf("logs burst %s: agent accepted %d/%d records", marker, accepted, BurstSize)
	return accepted
}

// SendSpansBurst sends BurstSize spans carrying marker to the agent's OTLP
// HTTP endpoint and returns how many the agent accepted.
func SendSpansBurst(endpoint, serviceName, marker string) int {
	accepted := 0
	for sent := 0; sent < BurstSize; sent += burstRequestSize {
		now := time.Now()
		spans := make([]map[string]any, 0, burstRequestSize)
		for i := sent; i < sent+burstRequestSize; i++ {
			traceSeqMu.Lock()
			if i%burstSpansPerTrace == 0 {
				traceSeq++
			}
			// X-Ray trace ID format: the first 4 bytes are the Unix epoch in seconds.
			traceID := fmt.Sprintf("%08x0000000000000000%08x", now.Unix(), traceSeq)
			traceSeqMu.Unlock()
			spans = append(spans, map[string]any{
				"traceId":           traceID,
				"spanId":            fmt.Sprintf("%016x", now.UnixNano()+int64(i)),
				"name":              "otlp-burst-span",
				"kind":              2,
				"startTimeUnixNano": strconv.FormatInt(now.Add(-time.Second).UnixNano(), 10),
				"endTimeUnixNano":   strconv.FormatInt(now.UnixNano(), 10),
				"attributes":        attrs("burst.marker", marker),
			})
		}
		payload, err := json.Marshal(map[string]any{
			"resourceSpans": []map[string]any{{
				"resource":   map[string]any{"attributes": attrs("service.name", serviceName)},
				"scopeSpans": []map[string]any{{"spans": spans}},
			}},
		})
		if err != nil {
			log.Printf("failed to build spans burst payload: %v", err)
			return accepted
		}
		if PostOTLP(endpoint, "/v1/traces", payload) {
			accepted += burstRequestSize
		}
	}
	log.Printf("spans burst %s: agent accepted %d/%d spans", marker, accepted, BurstSize)
	return accepted
}

// ValidateBurstDelivered counts the events in logGroup that carry marker and
// passes when all accepted records or spans arrived. accepted must be
// BurstSize, so a burst the agent refused cannot pass. Delivery is retried
// for ingestion lag.
func ValidateBurstDelivered(testName, logGroup, marker string, accepted int, since time.Time) status.TestResult {
	result := status.TestResult{Name: testName, Status: status.FAILED}
	if accepted != BurstSize {
		result.Reason = fmt.Errorf("agent accepted %d/%d items of burst %s", accepted, BurstSize, marker)
		return result
	}
	query := fmt.Sprintf(`filter @message like "%s" | stats count(*) as delivered`, marker)
	const maxRetries = 6
	const retryInterval = 30 * time.Second
	for attempt := 1; attempt <= maxRetries; attempt++ {
		rows, err := awsservice.GetLogQueryResults(logGroup, since.Add(-time.Minute).Unix(), time.Now().Unix(), query)
		delivered := 0
		if err != nil {
			result.Reason = fmt.Errorf("attempt %d: %s query failed: %w", attempt, logGroup, err)
		} else {
			delivered = countField(rows, "delivered")
			result.Reason = fmt.Errorf("attempt %d: %d/%d items of burst %s in %s", attempt, delivered, BurstSize, marker, logGroup)
		}
		log.Printf("[%s] %v", testName, result.Reason)
		if delivered == BurstSize {
			result.Status = status.SUCCESSFUL
			result.Reason = nil
			return result
		}
		if attempt < maxRetries {
			time.Sleep(retryInterval)
		}
	}
	return result
}

func countField(rows [][]types.ResultField, name string) int {
	for _, row := range rows {
		for _, field := range row {
			if aws.ToString(field.Field) == name {
				n, err := strconv.Atoi(strings.TrimSpace(aws.ToString(field.Value)))
				if err == nil {
					return n
				}
			}
		}
	}
	return 0
}
