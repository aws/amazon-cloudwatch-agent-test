// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

//go:build !windows

package https_proxy

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-cloudwatch-agent-test/environment"
	"github.com/aws/amazon-cloudwatch-agent-test/test/metric"
	"github.com/aws/amazon-cloudwatch-agent-test/util/awsservice"
	"github.com/aws/amazon-cloudwatch-agent-test/util/common"
	"github.com/aws/amazon-cloudwatch-agent-test/util/common/traces/base"
	"github.com/aws/amazon-cloudwatch-agent-test/util/common/traces/xray"
)

const (
	proxyAddr          = "127.0.0.1:3128"
	proxyURL           = "http://" + proxyAddr
	emfAddr            = "127.0.0.1:25888"
	squidAccessLog     = "/var/log/squid/access.log"
	commonConfigBackup = common.AgentCommonConfigFile + ".https_proxy.bak"
	emfNamespace       = "HttpsProxyTest"
	emfMetricName      = "emf_time_1"
	agentRuntime       = 3 * time.Minute
	traceInterval      = 6 * time.Second
	flushDelay         = 30 * time.Second
	readyTimeout       = 2 * time.Minute
	pollInterval       = 15 * time.Second
)

var (
	logsConnect = regexp.MustCompile(`TCP_TUNNEL/200 \d+ CONNECT logs\.[a-z0-9-]+\.amazonaws\.com(\.cn)?:443`)
	xrayConnect = regexp.MustCompile(`TCP_TUNNEL/200 \d+ CONNECT xray\.[a-z0-9-]+\.amazonaws\.com(\.cn)?:443`)
)

func init() {
	environment.RegisterEnvironmentMetaDataFlags()
}

func TestHttpsProxy(t *testing.T) {
	env := environment.GetEnvironmentMetaData()
	instanceID := awsservice.GetInstanceId()
	logGroup := fmt.Sprintf("https-proxy-emf-%s", instanceID)
	defer awsservice.DeleteLogGroup(logGroup)

	require.NoError(t, common.RunCommands(squidSetupCommands()), "failed to start squid")
	t.Cleanup(func() { _ = common.RunCommands(cleanupCommands()) })
	require.NoError(t, common.WaitForTCPPort(proxyAddr, readyTimeout))
	_, err := common.RunCommand("sudo truncate -s 0 " + squidAccessLog)
	require.NoError(t, err)
	require.NoError(t, common.RunCommands(proxyConfigCommands()), "failed to write proxy config")

	annotations := map[string]interface{}{
		"test_type":   "https_proxy",
		"instance_id": instanceID,
		"commit_sha":  env.CwaCommitSha,
	}
	generator := xray.NewLoadGenerator(&base.TraceGeneratorConfig{
		Interval:    traceInterval,
		Annotations: annotations,
	})

	startTime := time.Now()
	common.CopyFile(filepath.Join("resources", "config.json"), common.ConfigOutputPath)
	require.NoError(t, common.StartAgent(common.ConfigOutputPath, true, false), "failed to start the agent")
	require.NoError(t, common.WaitForTCPPort(emfAddr, readyTimeout))

	emfErr := make(chan error, 1)
	go func() {
		emfErr <- common.SendEMFMetrics(1, logGroup, emfNamespace, time.Minute, agentRuntime)
	}()
	traceErr := make(chan error, 1)
	go func() {
		traceErr <- generator.StartSendingTraces(context.Background())
	}()

	time.Sleep(agentRuntime)
	generator.StopSendingTraces()
	require.NoError(t, <-traceErr, "trace generator failed")
	require.NoError(t, <-emfErr, "EMF sender failed")
	time.Sleep(flushDelay)
	common.StopAgent()
	endTime := time.Now()

	t.Run("EMF", func(t *testing.T) {
		dims := []types.Dimension{{Name: aws.String("InstanceId"), Value: aws.String(logGroup)}}
		fetcher := metric.MetricValueFetcher{}
		require.Eventually(t, func() bool {
			values, err := fetcher.Fetch(emfNamespace, emfMetricName, dims, metric.AVERAGE, metric.MinuteStatPeriod)
			return err == nil && metric.IsAllValuesGreaterThanOrEqualToExpectedValue(emfMetricName, values, 1)
		}, readyTimeout, pollInterval, "%s not found in namespace %s", emfMetricName, emfNamespace)
	})

	t.Run("XRay", func(t *testing.T) {
		require.NoError(t, base.ValidateTraceSegments(startTime, endTime, annotations, nil))
	})

	t.Run("ProxyAccessLog", func(t *testing.T) {
		for name, pattern := range map[string]*regexp.Regexp{"CloudWatch Logs": logsConnect, "X-Ray": xrayConnect} {
			require.Eventually(t, func() bool {
				out, err := common.RunCommand("sudo cat " + squidAccessLog)
				return err == nil && pattern.MatchString(out)
			}, time.Minute, 5*time.Second, "no successful CONNECT to the %s endpoint in the squid access log", name)
		}
	})
}

func squidSetupCommands() []string {
	return []string{
		"sudo yum install -y squid",
		"sudo sed -i 's/^http_port .*/http_port " + proxyAddr + "/' /etc/squid/squid.conf",
		"sudo squid -k parse",
		"sudo systemctl restart squid",
	}
}

func proxyConfigCommands() []string {
	return []string{
		"sudo cp -a " + common.AgentCommonConfigFile + " " + commonConfigBackup,
		"echo '[proxy]' | sudo tee -a " + common.AgentCommonConfigFile,
		"echo 'https_proxy = \"" + proxyURL + "\"' | sudo tee -a " + common.AgentCommonConfigFile,
		"echo 'no_proxy = \"169.254.169.254,localhost,127.0.0.1\"' | sudo tee -a " + common.AgentCommonConfigFile,
	}
}

func cleanupCommands() []string {
	return []string{
		"if [ -f " + commonConfigBackup + " ]; then sudo mv -f " + commonConfigBackup + " " + common.AgentCommonConfigFile + "; fi",
		"sudo systemctl stop squid",
		"sudo rm -f " + squidAccessLog,
	}
}
