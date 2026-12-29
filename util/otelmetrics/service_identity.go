// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import "net"

// serviceNameSourceKeys are the resource keys that transform/cw_k8s_ci_v0_service_identity
// takes service.name from before it falls back to the scrape job name: the KServe
// InferenceService label, then the workload chain.
var serviceNameSourceKeys = []string{
	"k8s.pod.label.serving.kserve.io/inferenceservice",
	"k8s.deployment.name", "k8s.replicaset.name", "k8s.statefulset.name", "k8s.daemonset.name",
	"k8s.cronjob.name", "k8s.job.name", "k8s.pod.name", "k8s.container.name",
}

// ServiceInstanceID returns the service.instance.id that the chart's Container Insights
// service identity processor, transform/cw_k8s_ci_v0_service_identity (chart 8.0.1 and later,
// aws-observability/helm-charts#433), sets on a series with resource attributes res. It
// assumes that no pod has a resource.opentelemetry.io/service.instance.id annotation.
//
//   - A series about a container gets <k8s.namespace.name>.<k8s.pod.name>.<k8s.container.name>.
//   - A scraped series (scraped is true) keeps the scrape target <server.address>:<server.port>
//     when its service.name stays the job name, that is when it names no pod, workload,
//     container or InferenceService. This assumes that no workload is named like its job.
//   - Every other series has none, and ok is false.
func ServiceInstanceID(res map[string]string, scraped bool) (id string, ok bool) {
	namespace, pod, container := res["k8s.namespace.name"], res["k8s.pod.name"], res["k8s.container.name"]
	if namespace != "" && pod != "" && container != "" {
		return namespace + "." + pod + "." + container, true
	}
	if !scraped {
		return "", false
	}
	for _, k := range serviceNameSourceKeys {
		if _, has := res[k]; has {
			return "", false
		}
	}
	return net.JoinHostPort(res["server.address"], res["server.port"]), true
}
