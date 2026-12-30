// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
)

// promqlEscaper is the shared escaper for PromQL label values.
var promqlEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func promqlMetricSelector(metricName string) string {
	if strings.Contains(metricName, ".") {
		return fmt.Sprintf(`{"__name__"="%s",`, metricName)
	}
	return metricName + "{"
}

type cacheEntry struct {
	results []MetricResult
	err     error
}

// inflightFetch is one running fetch. Its waiters read entry after done is closed.
type inflightFetch struct {
	done  chan struct{}
	entry cacheEntry
}

// QueryCache provides session-scoped caching of PromQL queries.
// Each metric's first non-empty successful read is cached; later calls return it.
// Concurrent requests for the same metric are deduplicated via singleflight.
// Every fetch goes through QueryComplete, so results are never silently truncated. Its HTTP
// requests, shard re-fetches included, count against the client's concurrency limit.
type QueryCache struct {
	mu           sync.RWMutex
	filtered     map[string]cacheEntry
	unfiltered   map[string]cacheEntry
	client       *OtelMetricsClient
	cluster      string
	hostTypes    []string
	hostTypeAttr string
	registry     *SourceRegistry
	inflight     map[string]*inflightFetch // dedup concurrent fetches for same key
}

// QueryCacheOption configures optional QueryCache behavior.
type QueryCacheOption func(*QueryCache)

func WithHostTypes(hostTypes []string) QueryCacheOption {
	return func(qc *QueryCache) { qc.hostTypes = hostTypes }
}

// WithHostTypeAttribute overrides which resource attribute carries the host-type value used to
// split queries across hosts (default "host.type"). GKE's own `gcp` resourcedetection detector
// does not actually populate host.type even with it explicitly enabled in the collector config --
// confirmed empirically: a real CloudWatch metric for a GPU suite had no host.type attribute at
// all, while a node label we already apply (k8s.node.label.*) promoted correctly. gpu/gpu_dra set
// this to a node label we set ourselves (k8s.node.label.ci-test.example.com/host-type) instead of
// relying on resourcedetection for it.
func WithHostTypeAttribute(attr string) QueryCacheOption {
	return func(qc *QueryCache) { qc.hostTypeAttr = attr }
}

func WithSourceRegistry(registry *SourceRegistry) QueryCacheOption {
	return func(qc *QueryCache) { qc.registry = registry }
}

func NewQueryCache(client *OtelMetricsClient, clusterName string, opts ...QueryCacheOption) *QueryCache {
	qc := &QueryCache{
		filtered:     make(map[string]cacheEntry),
		unfiltered:   make(map[string]cacheEntry),
		inflight:     make(map[string]*inflightFetch),
		client:       client,
		cluster:      clusterName,
		hostTypeAttr: "host.type",
	}
	for _, opt := range opts {
		opt(qc)
	}
	return qc
}

// Get returns cached results for a metric filtered by cluster name.
// Concurrent calls for the same metric are deduplicated, and the callers that wait get the
// fetch's results or error. Only a non-empty success is cached, so the next call after an
// empty or failed read fetches again.
func (qc *QueryCache) Get(ctx context.Context, metricName string) ([]MetricResult, error) {
	qc.mu.Lock()
	if entry, ok := qc.filtered[metricName]; ok {
		qc.mu.Unlock()
		return entry.results, entry.err
	}
	if call, ok := qc.inflight[metricName]; ok {
		qc.mu.Unlock()
		<-call.done
		return call.entry.results, call.entry.err
	}
	call := &inflightFetch{done: make(chan struct{})}
	qc.inflight[metricName] = call
	qc.mu.Unlock()

	call.entry = qc.fetchFiltered(ctx, metricName)

	qc.mu.Lock()
	storeIfComplete(qc.filtered, metricName, call.entry)
	delete(qc.inflight, metricName)
	qc.mu.Unlock()
	close(call.done)

	return call.entry.results, call.entry.err
}

// storeIfComplete caches only a non-empty success. A transient miss or error would otherwise
// fail every later lookup for this metric within the same test binary run.
func storeIfComplete(cache map[string]cacheEntry, key string, entry cacheEntry) {
	if entry.err == nil && len(entry.results) > 0 {
		cache[key] = entry
	}
}

// fetchFiltered performs the actual HTTP query for a filtered metric, split by host type only
// when the registry (or WithHostTypes) gives the metric host types.
func (qc *QueryCache) fetchFiltered(ctx context.Context, metricName string) cacheEntry {
	escaped := promqlEscaper.Replace(qc.cluster)
	sel := promqlMetricSelector(metricName)

	var results []MetricResult
	var firstErr error

	targetHosts := qc.hostTypesFor(metricName)
	if len(targetHosts) > 0 {
		type queryResult struct {
			results []MetricResult
			err     error
		}
		ch := make(chan queryResult, len(targetHosts))
		var wg sync.WaitGroup

		for _, ht := range targetHosts {
			wg.Add(1)
			go func(hostType string) {
				defer wg.Done()
				promql := fmt.Sprintf(`%s"@resource.k8s.cluster.name"="%s","@resource.%s"="%s"}`, sel, escaped, qc.hostTypeAttr, hostType)
				r, err := qc.client.QueryComplete(ctx, promql)
				ch <- queryResult{results: r, err: err}
			}(ht)
		}

		go func() { wg.Wait(); close(ch) }()

		for qr := range ch {
			if qr.err != nil {
				if firstErr == nil {
					firstErr = qr.err
				}
				continue
			}
			results = append(results, qr.results...)
		}
	} else {
		// Cluster-scoped metrics are read here without a host.type matcher, so leaked host keys stay visible.
		promql := fmt.Sprintf(`%s"@resource.k8s.cluster.name"="%s"}`, sel, escaped)
		r, err := qc.client.QueryComplete(ctx, promql)
		results = r
		firstErr = err
	}

	// One failed host type makes the union incomplete, so it fails the whole fetch.
	if firstErr != nil {
		slog.Debug("query failed", "metric", metricName, "error", firstErr)
		return cacheEntry{err: firstErr}
	}
	return cacheEntry{results: results}
}

// hostTypesFor returns the host types Get splits the metric's query by; Get sees no series of
// other host types. Empty means one query with only the cluster matcher.
func (qc *QueryCache) hostTypesFor(metricName string) []string {
	if qc.registry != nil {
		return qc.registry.HostTypesFor(metricName)
	}
	return qc.hostTypes
}

// GetWithFilter returns results with additional PromQL label filters. Not cached.
func (qc *QueryCache) GetWithFilter(ctx context.Context, metricName string, extraFilters map[string]string) ([]MetricResult, error) {
	return qc.client.QueryComplete(ctx, promqlMetricSelector(metricName)+qc.filterMatchers(extraFilters)+"}")
}

// filterMatchers renders the cluster matcher plus extraFilters as PromQL label
// matchers. Keys starting with "@" (@resource.*, @instrumentation.*) are quoted;
// a leading "~" makes the match a regex.
func (qc *QueryCache) filterMatchers(extraFilters map[string]string) string {
	filters := fmt.Sprintf(`"@resource.k8s.cluster.name"="%s"`, promqlEscaper.Replace(qc.cluster))
	for key, value := range extraFilters {
		escapedVal := promqlEscaper.Replace(value)
		op := "="
		if strings.HasPrefix(key, "~") {
			key, op = strings.TrimPrefix(key, "~"), "=~"
		}
		if strings.HasPrefix(key, "@") {
			key = `"` + key + `"`
		}
		filters += fmt.Sprintf(`,%s%s"%s"`, key, op, escapedVal)
	}
	return filters
}

// GetUnfiltered returns results without cluster filtering. Cached separately.
func (qc *QueryCache) GetUnfiltered(ctx context.Context, metricName string) ([]MetricResult, error) {
	qc.mu.RLock()
	if entry, ok := qc.unfiltered[metricName]; ok {
		qc.mu.RUnlock()
		return entry.results, entry.err
	}
	qc.mu.RUnlock()

	qc.mu.Lock()
	if entry, ok := qc.unfiltered[metricName]; ok {
		qc.mu.Unlock()
		return entry.results, entry.err
	}
	qc.mu.Unlock()

	results, queryErr := qc.client.QueryComplete(ctx, metricName)
	entry := cacheEntry{results: results, err: queryErr}

	qc.mu.Lock()
	storeIfComplete(qc.unfiltered, metricName, entry)
	qc.mu.Unlock()

	return entry.results, entry.err
}
