// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

// Package container_insights_logs checks the container logs of OTel Container Insights when the
// agent is configured with agent JSON (opentelemetry.collect.container_insights, role node, logs
// enabled) rather than the Helm chart. The agent derives k8s.pod.name, k8s.namespace.name and
// k8s.container.name from each log file path; the test reads records of a pod with two containers
// from the application log group and checks that every record carries its own pod, namespace and
// container.
package container_insights_logs

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/test/otel_collect/otlpvalidation"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
)

// The writer pod is created by the terraform module terraform/eks/daemon/otel-agent-json-ci-logs.
const (
	writerNamespace = "ci-logs-e2e"
	writerPod       = "ci-logs-e2e-writer"
	markerPrefix    = "ci-logs-e2e-marker"

	lookback      = 30 * time.Minute
	attempts      = 20
	retryInterval = 30 * time.Second
)

var writerContainers = []string{"writer-a", "writer-b"}

func init() {
	environment.RegisterEnvironmentMetaDataFlags()
}

func TestContainerLogAttributes(t *testing.T) {
	env := environment.GetEnvironmentMetaData()
	require.NotEmpty(t, env.EKSClusterName, "eksClusterName flag is required")
	group := fmt.Sprintf("/aws/otel/containerinsights/%s/application", env.EKSClusterName)

	for _, container := range writerContainers {
		t.Run(container, func(t *testing.T) {
			marker := fmt.Sprintf("%s-%s", markerPrefix, container)
			records := recordsWithMarker(t, group, marker)
			for _, rec := range records {
				attrs := rec.Resource.Attributes
				assert.Equal(t, writerPod, attrs["k8s.pod.name"], "k8s.pod.name of %q", rec.Body)
				assert.Equal(t, writerNamespace, attrs["k8s.namespace.name"], "k8s.namespace.name of %q", rec.Body)
				assert.Equal(t, container, attrs["k8s.container.name"], "k8s.container.name of %q", rec.Body)
				assert.Equal(t, env.EKSClusterName, attrs["k8s.cluster.name"], "k8s.cluster.name of %q", rec.Body)
				for _, tmp := range []string{"pod", "namespace", "container"} {
					assert.NotContains(t, attrs, tmp, "regex capture %q left on the resource of %q", tmp, rec.Body)
				}
			}
		})
	}
}

// recordsWithMarker polls Logs Insights until group holds at least one OTLP log record whose
// message contains marker, and returns the parsed records.
func recordsWithMarker(t *testing.T, group, marker string) []otlpvalidation.LogRecord {
	t.Helper()
	q := fmt.Sprintf("fields @message | filter @message like %q | limit 100", marker)
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(retryInterval)
		}
		end := time.Now()
		rows, err := awsservice.GetLogQueryResults(group, end.Add(-lookback).Unix(), end.Unix(), q)
		if err != nil {
			lastErr = err
			continue
		}
		var records []otlpvalidation.LogRecord
		for _, row := range rows {
			for _, field := range row {
				if aws.ToString(field.Field) != "@message" {
					continue
				}
				var rec otlpvalidation.LogRecord
				if err := json.Unmarshal([]byte(aws.ToString(field.Value)), &rec); err != nil {
					lastErr = fmt.Errorf("parsing record %q: %w", aws.ToString(field.Value), err)
					continue
				}
				records = append(records, rec)
			}
		}
		if len(records) > 0 {
			return records
		}
	}
	require.NoError(t, lastErr, "querying %s for %s", group, marker)
	require.Fail(t, "no records", "no records with %s in %s after %d attempts", marker, group, attempts)
	return nil
}
