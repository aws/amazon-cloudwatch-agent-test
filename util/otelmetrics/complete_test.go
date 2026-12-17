// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package otelmetrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fakeEvalTime = "1700000000.123"

type fakeSeries struct {
	labels map[string]string
	stale  bool // occupies the cap like a recently ended series, but has no sample
}

type fakeRequest struct {
	query, time string
}

// fakePromQL mimics the endpoint: plain selectors are capped at limit series (stale ones
// included), aggregations warn when capped, and `=""` matches an absent label only for emptyMatchesAbsent.
type fakePromQL struct {
	t                  *testing.T
	series             []fakeSeries
	limit              int
	countOffset        int    // added to count() without by, to simulate an inconsistent endpoint
	prefixOffset       int    // added to the first prefix group of a label_replace count, likewise
	brokenNotRegex     bool   // make !~ match everything, so shards overlap
	emptyMatchesAbsent string // label whose `=""` matches absent, as @resource.host.type does on the endpoint
	mu                 sync.Mutex
	requests           []fakeRequest
}

func (f *fakePromQL) handler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	query, ts := q.Get("query"), q.Get("time")
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{query: query, time: ts})
	f.mu.Unlock()
	if ts == "" {
		ts = fakeEvalTime
	}

	type result struct {
		Metric map[string]string `json:"metric"`
		Value  []json.RawMessage `json:"value"`
	}
	resp := struct {
		Status   string   `json:"status"`
		Warnings []string `json:"warnings,omitempty"`
		Data     struct {
			ResultType string   `json:"resultType"`
			Result     []result `json:"result"`
		} `json:"data"`
	}{Status: "success"}
	resp.Data.ResultType = "vector"
	sample := func(metric map[string]string, v int) result {
		return result{Metric: metric, Value: []json.RawMessage{json.RawMessage(ts), json.RawMessage(strconv.Quote(strconv.Itoa(v)))}}
	}

	switch {
	case strings.HasPrefix(query, "topk("):
		m := regexp.MustCompile(`^topk\((\d+),(.*)\)$`).FindStringSubmatch(query)
		if m == nil {
			f.badRequest(w, "unexpected topk query %q", query)
			return
		}
		k, _ := strconv.Atoi(m[1])
		for _, s := range f.match(m[2]) {
			if !s.stale && len(resp.Data.Result) < k {
				resp.Data.Result = append(resp.Data.Result, sample(s.labels, 1))
			}
		}
	case strings.HasPrefix(query, "count by ("):
		label, inner, ok := parseCountBy(query)
		if !ok {
			f.badRequest(w, "unexpected count by query %q", query)
			return
		}
		groups := map[string]int{}
		if lr, isReplace := parseLabelReplace(inner); isReplace {
			if lr == nil || lr.dst != label {
				f.badRequest(w, "unexpected label_replace query %q", query)
				return
			}
			re := regexp.MustCompile("^(?:" + lr.regex + ")$")
			for _, s := range f.match(lr.selector) {
				if !s.stale {
					key := ""
					if m := re.FindStringSubmatch(s.labels[lr.src]); m != nil {
						key = m[1]
					}
					groups[key]++
				}
			}
			first := ""
			for k := range groups {
				if k != "" && (first == "" || k < first) {
					first = k
				}
			}
			if first != "" {
				groups[first] += f.prefixOffset
			}
		} else {
			for _, s := range f.match(inner) {
				if !s.stale {
					groups[s.labels[label]]++
				}
			}
		}
		keys := make([]string, 0, len(groups))
		for k := range groups {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > f.limit {
			keys = keys[:f.limit]
			resp.Warnings = []string{fmt.Sprintf("results truncated due to series limit (%d).", f.limit)}
		}
		for _, k := range keys {
			m := map[string]string{}
			if k != "" {
				m[label] = k
			}
			resp.Data.Result = append(resp.Data.Result, sample(m, groups[k]))
		}
	case strings.HasPrefix(query, "count("):
		n := 0
		for _, s := range f.match(query[len("count(") : len(query)-1]) {
			if !s.stale {
				n++
			}
		}
		if n > 0 {
			resp.Data.Result = append(resp.Data.Result, sample(map[string]string{}, n+f.countOffset))
		}
	default:
		matched := f.match(query)
		capped := len(matched) > f.limit
		if capped {
			matched = matched[:f.limit]
		}
		for _, s := range matched {
			if !s.stale {
				resp.Data.Result = append(resp.Data.Result, sample(s.labels, 1))
			}
		}
		// The endpoint warns only when the capped output is full, so stale series hide it.
		if capped && len(resp.Data.Result) == f.limit {
			resp.Warnings = []string{fmt.Sprintf("results truncated due to series limit (%d).", f.limit)}
		}
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		f.t.Errorf("encoding response: %v", err)
	}
}

// badRequest reports a query the fake cannot parse; the handler runs off the test goroutine.
func (f *fakePromQL) badRequest(w http.ResponseWriter, format string, args ...interface{}) {
	f.t.Errorf(format, args...)
	http.Error(w, fmt.Sprintf(format, args...), http.StatusBadRequest)
}

func (f *fakePromQL) match(selector string) []fakeSeries {
	matchers, ok := parseFakeSelector(selector)
	if !ok {
		f.t.Errorf("unparseable selector %q", selector)
		return nil
	}
	var out []fakeSeries
	for _, s := range f.series {
		ok := true
		for _, m := range matchers {
			v, present := s.labels[m.key]
			switch m.op {
			case "=":
				ok = present && v == m.val || !present && m.val == "" && m.key == f.emptyMatchesAbsent
			case "=~":
				ok = regexp.MustCompile("^(?:" + m.val + ")$").MatchString(v)
			case "!~":
				ok = f.brokenNotRegex || !regexp.MustCompile("^(?:"+m.val+")$").MatchString(v)
			default:
				f.t.Errorf("unsupported matcher op %q", m.op)
				ok = false
			}
			if !ok {
				break
			}
		}
		if ok {
			out = append(out, s)
		}
	}
	return out
}

func (f *fakePromQL) queries() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

type fakeMatcher struct{ key, op, val string }

func parseCountBy(q string) (string, string, bool) {
	m := regexp.MustCompile(`^count by \("((?:[^"\\]|\\.)*)"\)\((.*)\)$`).FindStringSubmatch(q)
	if m == nil {
		return "", "", false
	}
	return unescape(m[1]), m[2], true
}

type fakeLabelReplace struct{ selector, dst, src, regex string }

// parseLabelReplace parses label_replace(selector, "dst", "$1", "src", "regex"). It reports
// whether s is a label_replace call, and returns nil when the call has another shape.
func parseLabelReplace(s string) (*fakeLabelReplace, bool) {
	if !strings.HasPrefix(s, "label_replace(") {
		return nil, false
	}
	str := `"((?:[^"\\]|\\.)*)"`
	m := regexp.MustCompile(`^label_replace\((.*), ` + str + `, "\$1", ` + str + `, ` + str + `\)$`).FindStringSubmatch(s)
	if m == nil {
		return nil, true
	}
	return &fakeLabelReplace{selector: m[1], dst: unescape(m[2]), src: unescape(m[3]), regex: unescape(m[4])}, true
}

func parseFakeSelector(s string) ([]fakeMatcher, bool) {
	open := strings.IndexByte(s, '{')
	if open < 0 {
		return []fakeMatcher{{"__name__", "=", s}}, true
	}
	var out []fakeMatcher
	if open > 0 {
		out = append(out, fakeMatcher{"__name__", "=", s[:open]})
	}
	re := regexp.MustCompile(`^\s*(?:"((?:[^"\\]|\\.)*)"|([a-zA-Z_][a-zA-Z0-9_]*))\s*(=~|!~|=)\s*"((?:[^"\\]|\\.)*)"\s*,?`)
	body := s[open+1 : len(s)-1]
	for strings.TrimSpace(body) != "" {
		m := re.FindStringSubmatch(body)
		if m == nil {
			return nil, false
		}
		key := m[2]
		if m[1] != "" {
			key = unescape(m[1])
		}
		out = append(out, fakeMatcher{key, m[3], unescape(m[4])})
		body = body[len(m[0]):]
	}
	return out, true
}

func unescape(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(s)
}

func newFake(t *testing.T, limit int, series []fakeSeries) (*fakePromQL, *OtelMetricsClient) {
	f := &fakePromQL{t: t, series: series, limit: limit}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL)
	c.seriesLimit = limit
	return f, c
}

// podSeries builds kube_pod_info-like series: perNode pods on each node, plus extra.
func podSeries(nodes, perNode int) []fakeSeries {
	var out []fakeSeries
	for n := 0; n < nodes; n++ {
		for p := 0; p < perNode; p++ {
			out = append(out, fakeSeries{labels: map[string]string{
				"__name__":                     "kube_pod_info",
				"@resource.k8s.cluster.name":   "c1",
				"@resource.k8s.node.name":      fmt.Sprintf("ip-10-0-%d-1.ec2.internal", n),
				"@resource.k8s.pod.name":       fmt.Sprintf("pod-%d-%d", n, p),
				"@resource.k8s.namespace.name": "default",
				"@instrumentation.@name":       "ksm",
				"@aws.account":                 "123456789012",
				"__type__":                     "Gauge",
			}})
		}
	}
	return out
}

const podSelector = `kube_pod_info{"@resource.k8s.cluster.name"="c1"}`

func podNames(results []MetricResult) map[string]bool {
	out := map[string]bool{}
	for _, r := range results {
		out[r.Labels.Resource["k8s.pod.name"]] = true
	}
	return out
}

func countQueries(reqs []fakeRequest, pred func(string) bool) int {
	n := 0
	for _, r := range reqs {
		if pred(r.query) {
			n++
		}
	}
	return n
}

func isPlain(q string) bool { return !strings.HasPrefix(q, "count") }

// assertOneEvalTime checks that the client pinned every request to the same evaluation time.
func assertOneEvalTime(t *testing.T, reqs []fakeRequest) {
	t.Helper()
	require.NotEmpty(t, reqs)
	require.NotEmpty(t, reqs[0].time, "the client must pick the evaluation time: %s", reqs[0].query)
	for _, r := range reqs {
		assert.Equal(t, reqs[0].time, r.time, "every query is pinned to one evaluation time: %s", r.query)
	}
}

func TestQueryComplete_NotTruncatedIsOneDataQuery(t *testing.T) {
	f, c := newFake(t, 10, podSeries(2, 3))

	results, err := c.QueryComplete(context.Background(), podSelector)
	require.NoError(t, err)
	assert.Len(t, results, 6)

	reqs := f.queries()
	require.Len(t, reqs, 2, "expected the selector plus one count(): %+v", reqs)
	assert.ElementsMatch(t, []string{podSelector, "count(" + podSelector + ")"}, []string{reqs[0].query, reqs[1].query})
	assertOneEvalTime(t, reqs)
}

func TestQueryComplete_SelectorAndCountRunTogether(t *testing.T) {
	f := &fakePromQL{t: t, series: podSeries(2, 3), limit: 10}
	var mu sync.Mutex
	arrived := 0
	both := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if arrived++; arrived == 2 {
			close(both)
		}
		mu.Unlock()
		// Answer only once both requests are in flight, which a client that waits for one cannot do.
		select {
		case <-both:
		case <-time.After(2 * time.Second):
			t.Errorf("request %q was not sent together with the other one", r.URL.Query().Get("query"))
		}
		f.handler(w, r)
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL)
	c.seriesLimit = 10

	results, err := c.QueryComplete(context.Background(), podSelector)
	require.NoError(t, err)
	assert.Len(t, results, 6)
	assertOneEvalTime(t, f.queries())
}

func TestEvalTimeAt(t *testing.T) {
	assert.Equal(t, "1700000005", evalTimeAt(time.Unix(1700000010, 900e6)), "Unix seconds, evalTimeLag in the past")
}

func TestQueryComplete_TruncatedShardsByNode(t *testing.T) {
	series := podSeries(6, 5)
	series[0].stale, series[7].stale = true, true // stale series still use up the cap
	f, c := newFake(t, 10, series)

	results, err := c.QueryComplete(context.Background(), podSelector)
	require.NoError(t, err)
	assert.Len(t, results, 28)
	assert.Len(t, podNames(results), 28, "every live pod exactly once")

	reqs := f.queries()
	assert.Equal(t, 1, countQueries(reqs, func(q string) bool {
		return q == `count by ("@resource.k8s.node.name")(`+podSelector+")"
	}))
	shards := countQueries(reqs, func(q string) bool { return isPlain(q) && strings.Contains(q, `"@resource.k8s.node.name"`) })
	assert.GreaterOrEqual(t, shards, 4, "28 series under a cap of 10 need at least 4 shards")
	assert.Equal(t, 2, countQueries(reqs, func(q string) bool { return q == "count("+podSelector+")" }), "count() before and after")
	assertOneEvalTime(t, reqs)
}

func TestQueryComplete_AbsentNodeShardUsesNotRegex(t *testing.T) {
	series := podSeries(3, 4)
	for i := 0; i < 3; i++ {
		series = append(series, fakeSeries{labels: map[string]string{
			"__name__":                   "kube_pod_info",
			"@resource.k8s.cluster.name": "c1",
			"@resource.k8s.pod.name":     fmt.Sprintf("pending-%d", i),
		}})
	}
	f, c := newFake(t, 5, series)

	results, err := c.QueryComplete(context.Background(), podSelector)
	require.NoError(t, err)
	assert.Len(t, results, 15)
	names := podNames(results)
	for i := 0; i < 3; i++ {
		assert.True(t, names[fmt.Sprintf("pending-%d", i)], "series without a node must be returned")
	}

	reqs := f.queries()
	assert.Equal(t, 1, countQueries(reqs, func(q string) bool {
		return strings.Contains(q, `"@resource.k8s.node.name"!~".+"`)
	}))
	assert.Zero(t, countQueries(reqs, func(q string) bool {
		return strings.Contains(q, `"@resource.k8s.node.name"=""`)
	}), `="" does not match an absent label on this endpoint`)
}

func TestQueryComplete_SingleNodeOverLimitSplitsFurther(t *testing.T) {
	var series []fakeSeries
	for cpu := 0; cpu < 8; cpu++ {
		for _, mode := range []string{"idle", "user", "system"} {
			series = append(series, fakeSeries{labels: map[string]string{
				"__name__":                   "node_cpu_seconds_total",
				"@resource.k8s.cluster.name": "c1",
				"@resource.k8s.node.name":    "big-node",
				"cpu":                        strconv.Itoa(cpu),
				"mode":                       mode,
			}})
		}
	}
	f, c := newFake(t, 10, series)

	results, err := c.QueryComplete(context.Background(), `node_cpu_seconds_total{"@resource.k8s.cluster.name"="c1"}`)
	require.NoError(t, err)
	assert.Len(t, results, 24)
	assert.Positive(t, countQueries(f.queries(), func(q string) bool { return strings.HasPrefix(q, `count by ("cpu")`) }),
		"one node holds every series, so the split must fall through to the cpu label")
}

func TestQueryComplete_SkipsLabelWithTooManyValues(t *testing.T) {
	var series []fakeSeries
	for i := 0; i < 20; i++ {
		series = append(series, fakeSeries{labels: map[string]string{
			"__name__": "m",
			"id":       strconv.Itoa(i),
			"zone":     fmt.Sprintf("z%d", i%3),
		}})
	}
	f, c := newFake(t, 10, series)

	results, err := c.QueryComplete(context.Background(), `m{}`)
	require.NoError(t, err)
	assert.Len(t, results, 20)
	reqs := f.queries()
	assert.Equal(t, 1, countQueries(reqs, func(q string) bool { return strings.HasPrefix(q, `count by ("id")`) }))
	assert.Equal(t, 3, countQueries(reqs, func(q string) bool { return isPlain(q) && strings.Contains(q, `"zone"="z`) }))
}

// unsplittablePrefix is a common value prefix too long for a matcher, so no prefix shard can hold it.
var unsplittablePrefix = strings.Repeat("x", maxMatcherValueLen)

const karpenterSelector = `karpenter_cloudprovider_instance_type_cpu_cores{"@resource.k8s.cluster.name"="c1"}`

// karpenterSeries builds one series per instance type, all on the Karpenter controller's one resource.
func karpenterSeries(types []string) []fakeSeries {
	out := make([]fakeSeries, 0, len(types))
	for _, it := range types {
		out = append(out, fakeSeries{labels: map[string]string{
			"__name__":                   "karpenter_cloudprovider_instance_type_cpu_cores",
			"@resource.k8s.cluster.name": "c1",
			"@resource.k8s.node.name":    "ip-10-0-0-1.ec2.internal",
			"@resource.k8s.pod.name":     "karpenter-0",
			"instance_type":              it,
		}})
	}
	return out
}

// instanceTypes returns 4 sizes of each family, in family order.
func instanceTypes(families ...string) []string {
	var out []string
	for _, f := range families {
		for _, size := range []string{"large", "xlarge", "2xlarge", "4xlarge"} {
			out = append(out, f+"."+size)
		}
	}
	return out
}

// assertEachInstanceTypeOnce checks that results hold every one of types exactly once.
func assertEachInstanceTypeOnce(t *testing.T, types []string, results []MetricResult) {
	t.Helper()
	got := map[string]int{}
	for _, r := range results {
		got[r.Labels.AllLabels()["instance_type"]]++
	}
	want := map[string]int{}
	for _, it := range types {
		want[it] = 1
	}
	assert.Equal(t, want, got)
}

func isPrefixCount(q string) bool { return strings.Contains(q, `)(label_replace(`) }

func TestQueryComplete_LabelWithMoreValuesThanLimitSplitsByPrefix(t *testing.T) {
	types := instanceTypes("c5", "c6i", "m5", "m6i", "r5", "r6i", "t3")
	f, c := newFake(t, 10, karpenterSeries(types))

	results, err := c.QueryComplete(context.Background(), karpenterSelector)
	require.NoError(t, err, "instance_type has 28 values under a cap of 10, so its count by is capped too")
	assertEachInstanceTypeOnce(t, types, results)

	reqs := f.queries()
	assert.Equal(t, 1, countQueries(reqs, func(q string) bool {
		return q == `count by ("__shard_prefix")(label_replace(`+karpenterSelector+`, "__shard_prefix", "$1", "instance_type", "(.).*"))`
	}))
	for _, family := range []string{"c", "m", "r", "t"} {
		assert.Equal(t, 1, countQueries(reqs, func(q string) bool {
			return isPlain(q) && strings.Contains(q, `"instance_type"=~"`+family+`.*"`)
		}), "one shard per first letter: %s", family)
	}
	assertOneEvalTime(t, reqs)
}

func TestQueryComplete_PrefixShardOverLimitUsesLongerPrefix(t *testing.T) {
	types := []string{
		"m5.large", "m5.xlarge", "m5.2xlarge", "m5.4xlarge", "m5.8xlarge", "m5.12xlarge", "m5.16xlarge", "m5.24xlarge", "m5.metal",
		"m5d.large", "m5d.xlarge", "m5d.2xlarge", "m5d.4xlarge", "m6i.large", "m6i.xlarge",
		"c5.large", "c5.xlarge", "r5.large", "t3.micro", "t3.small",
	}
	f, c := newFake(t, 10, karpenterSeries(types))

	results, err := c.QueryComplete(context.Background(), karpenterSelector)
	require.NoError(t, err)
	assertEachInstanceTypeOnce(t, types, results)

	reqs := f.queries()
	for _, matcher := range []string{`"instance_type"=~"m.*"`, `"instance_type"=~"m5.*"`, `"instance_type"=~"m5\\..*"`} {
		assert.Positive(t, countQueries(reqs, func(q string) bool { return isPlain(q) && strings.HasSuffix(q, ","+matcher+"}") }),
			"the 15 m types and then the 13 m5 types are each over the cap of 10: %s", matcher)
	}
}

func TestQueryComplete_LongSharedPrefixPastSampleCommonPrefix(t *testing.T) {
	var types []string
	for i := 0; i < 40; i++ {
		types = append(types, fmt.Sprintf("arn:aws:ec2:us-east-1:111122223333:volume/vol-0%02d", i))
	}
	f, c := newFake(t, 10, karpenterSeries(types))

	results, err := c.QueryComplete(context.Background(), karpenterSelector)
	require.NoError(t, err, "the sample holds vol-000 to vol-009, so its common prefix vol-00 overshoots the one that all values share")
	assertEachInstanceTypeOnce(t, types, results)
	for d := 0; d < 4; d++ {
		assert.Equal(t, 1, countQueries(f.queries(), func(q string) bool {
			return isPlain(q) && strings.HasSuffix(q, fmt.Sprintf(`,"instance_type"=~"arn:aws:ec2:us-east-1:111122223333:volume/vol-0%d.*"}`, d))
		}), "one shard per digit after vol-0: %d", d)
	}
}

func TestQueryComplete_PrefixShardsEscapeRegexMetacharacters(t *testing.T) {
	types := []string{"a.b1", "a.b2", "a.b3", "a+b1", "a+b2", "a|b1", "a(b1", `a"b1`, `a\b1`, "x"}
	f, c := newFake(t, 6, karpenterSeries(types))

	results, err := c.QueryComplete(context.Background(), karpenterSelector)
	require.NoError(t, err, "an unescaped prefix such as a. or a| would overlap other shards")
	assertEachInstanceTypeOnce(t, types, results)
	assert.Positive(t, countQueries(f.queries(), func(q string) bool { return strings.Contains(q, `"instance_type"=~"a\\..*"`) }))
}

func TestQueryComplete_PrefixTotalsThatDoNotAddUpAreError(t *testing.T) {
	for _, offset := range []int{-1, 1} {
		t.Run(strconv.Itoa(offset), func(t *testing.T) {
			f, c := newFake(t, 10, karpenterSeries(instanceTypes("c5", "c6i", "m5", "m6i", "r5", "r6i", "t3")))
			f.prefixOffset = offset

			results, err := c.QueryComplete(context.Background(), karpenterSelector)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrTruncated), "got %v", err)
			assert.Contains(t, err.Error(), "no label divides the result further")
			assert.Empty(t, results, "no partial result")
			assert.Positive(t, countQueries(f.queries(), isPrefixCount), "the prefix split was tried and rejected")
		})
	}
}

func TestQueryComplete_PrefixSplitTriesLabelPastCandidateLimit(t *testing.T) {
	types := instanceTypes("c5", "c6i", "m5", "m6i", "r5")
	series := karpenterSeries(types)
	for i := range series {
		// Two labels that rank before instance_type, have too many values and share a prefix too long to split.
		series[i].labels["a_uid"] = unsplittablePrefix + strconv.Itoa(i)
		series[i].labels["b_uid"] = unsplittablePrefix + strconv.Itoa(i)
	}
	f, c := newFake(t, 10, series)

	results, err := c.QueryComplete(context.Background(), karpenterSelector)
	require.NoError(t, err, "instance_type is the fourth candidate, past maxSplitCandidates")
	assertEachInstanceTypeOnce(t, types, results)
	assert.Zero(t, countQueries(f.queries(), func(q string) bool { return strings.HasPrefix(q, `count by ("instance_type")`) }),
		"labels past the cut are split by prefix only")
}

func TestQueryComplete_InconsistentCountIsError(t *testing.T) {
	f, c := newFake(t, 10, podSeries(6, 5))
	f.countOffset = 3 // count() claims 33, but every split only accounts for 30

	_, err := c.QueryComplete(context.Background(), podSelector)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrTruncated), "got %v", err)
}

func TestQueryComplete_ShardTotalMismatchIsError(t *testing.T) {
	series := podSeries(3, 4)
	for i := 0; i < 3; i++ {
		series = append(series, fakeSeries{labels: map[string]string{
			"__name__":                   "kube_pod_info",
			"@resource.k8s.cluster.name": "c1",
			"@resource.k8s.pod.name":     fmt.Sprintf("pending-%d", i),
		}})
	}
	f, c := newFake(t, 5, series)
	f.brokenNotRegex = true // the absent-node shard overlaps the node shards

	_, err := c.QueryComplete(context.Background(), podSelector)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrTruncated), "got %v", err)
	assert.Contains(t, err.Error(), "shards returned 17 series but count() was 15 before and 15 after")
}

func TestQueryComplete_UnsplittableIsError(t *testing.T) {
	var series []fakeSeries
	for i := 0; i < 20; i++ {
		series = append(series, fakeSeries{labels: map[string]string{"__name__": "m", "id": unsplittablePrefix + strconv.Itoa(i)}})
	}
	_, c := newFake(t, 10, series)
	// id has 20 values, so its count by is capped too, and they share a prefix too long for a
	// matcher; nothing else varies.
	_, err := c.QueryComplete(context.Background(), `m{}`)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrTruncated), "got %v", err)
}

func TestQueryComplete_EmptyResultWithLiveSeries(t *testing.T) {
	series := podSeries(2, 3)
	stale := make([]fakeSeries, 0, 5)
	for i := 0; i < 5; i++ {
		s := podSeries(1, 1)[0]
		s.labels["@resource.k8s.pod.name"] = fmt.Sprintf("done-%d", i)
		s.stale = true
		stale = append(stale, s)
	}
	f, c := newFake(t, 5, append(stale, series...))

	results, err := c.QueryComplete(context.Background(), podSelector)
	require.NoError(t, err)
	assert.Len(t, results, 6, "the first query sees only stale series, yet six are live")
	assertOneEvalTime(t, f.queries())
}

func TestQueryComplete_NoSeriesIsEmptyResult(t *testing.T) {
	f, c := newFake(t, 10, podSeries(1, 2))

	results, err := c.QueryComplete(context.Background(), `{"__name__"="absent_metric"}`)
	require.NoError(t, err, "count() of nothing is an empty vector, not an error")
	assert.Empty(t, results)
	assert.Len(t, f.queries(), 2, "expected the selector plus one count()")
}

func TestQueryComplete_NonSelectorPassesThrough(t *testing.T) {
	f, c := newFake(t, 10, podSeries(1, 2))
	_, err := c.QueryComplete(context.Background(), "count("+podSelector+")")
	require.NoError(t, err)
	assert.Len(t, f.queries(), 1)
}

func TestQueryComplete_WarnedSelectorStillShards(t *testing.T) {
	f, c := newFake(t, 10, podSeries(4, 5))

	results, err := c.QueryComplete(context.Background(), podSelector)
	require.NoError(t, err)
	assert.Len(t, results, 20)
	assert.Positive(t, countQueries(f.queries(), func(q string) bool { return strings.HasPrefix(q, "count by (") }))
}

func TestQuery_TruncationWarningKeepsResults(t *testing.T) {
	_, c := newFake(t, 3, podSeries(2, 3))
	results, err := c.Query(context.Background(), podSelector)
	require.NoError(t, err, "Query stays a single best-effort request")
	assert.Len(t, results, 3)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"success","warnings":["results truncated due to series limit (500)."],"data":{"resultType":"matrix","result":[{"metric":{"a":"b"},"values":[[1,"1"]]}]}}`)
	}))
	defer srv.Close()
	rr, err := newTestClient(srv.URL).QueryRange(context.Background(), "up", time.Unix(0, 0), time.Unix(60, 0), time.Minute)
	require.NoError(t, err)
	assert.Len(t, rr, 1)
}

func TestQueryCache_GetReturnsEverySeriesWhenTruncated(t *testing.T) {
	f, c := newFake(t, 10, podSeries(5, 7))
	qc := NewQueryCache(c, "c1")

	results, err := qc.Get(context.Background(), "kube_pod_info")
	require.NoError(t, err)
	assert.Len(t, results, 35)

	n := len(f.queries())
	again, err := qc.Get(context.Background(), "kube_pod_info")
	require.NoError(t, err)
	assert.Len(t, again, 35)
	assert.Len(t, f.queries(), n, "a cached metric must not be re-queried")
}

func TestQueryCache_TruncatedHostTypeFailsFetch(t *testing.T) {
	series := podSeries(1, 3)
	for i := range series {
		series[i].labels["@resource.host.type"] = "a"
	}
	for i := 0; i < 20; i++ { // host type b cannot be split, so its shard fetch fails
		series = append(series, fakeSeries{labels: map[string]string{
			"__name__": "kube_pod_info", "@resource.k8s.cluster.name": "c1",
			"@resource.host.type": "b", "id": unsplittablePrefix + strconv.Itoa(i),
		}})
	}
	_, c := newFake(t, 10, series)
	qc := NewQueryCache(c, "c1", WithHostTypes([]string{"a", "b"}))

	results, err := qc.Get(context.Background(), "kube_pod_info")
	require.Error(t, err, "the 3 series of host type a are not the whole result")
	assert.True(t, errors.Is(err, ErrTruncated), "got %v", err)
	assert.Empty(t, results)
}

// newPeakFake serves f with a short delay per request and reports the most requests in flight
// at once. The client allows slots requests in flight.
func newPeakFake(t *testing.T, f *fakePromQL, slots int) (*OtelMetricsClient, func() int) {
	var inflight, peak int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inflight++
		if inflight > peak {
			peak = inflight
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		f.handler(w, r)
		mu.Lock()
		inflight--
		mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL)
	c.seriesLimit = f.limit
	c.slots = make(chan struct{}, slots)
	return c, func() int {
		mu.Lock()
		defer mu.Unlock()
		return peak
	}
}

func TestQueryCache_ShardRequestsStayWithinConcurrencyLimit(t *testing.T) {
	var series []fakeSeries
	for _, ht := range []string{"a", "b"} {
		for _, s := range podSeries(6, 5) {
			s.labels["@resource.host.type"] = ht
			s.labels["@resource.k8s.node.name"] += "-" + ht
			series = append(series, s)
		}
	}
	c, peak := newPeakFake(t, &fakePromQL{t: t, series: series, limit: 10}, 2)
	qc := NewQueryCache(c, "c1", WithHostTypes([]string{"a", "b"}))

	results, err := qc.Get(context.Background(), "kube_pod_info")
	require.NoError(t, err)
	assert.Len(t, results, 60)
	assert.LessOrEqual(t, peak(), 2, "shard re-fetches must share the client's concurrency limit")
}

// The limit is on the client, so it bounds direct QueryComplete calls and the cache together,
// at every shard level, and a parent shard never holds a slot that its children wait for.
func TestClient_LimitBoundsDirectCallsAndEveryShardLevel(t *testing.T) {
	series := podSeries(6, 5)
	for cpu := 0; cpu < 8; cpu++ {
		for _, mode := range []string{"idle", "user", "system"} {
			series = append(series, fakeSeries{labels: map[string]string{
				"__name__":                   "node_cpu_seconds_total",
				"@resource.k8s.cluster.name": "c1",
				"@resource.k8s.node.name":    "big-node",
				"cpu":                        strconv.Itoa(cpu),
				"mode":                       mode,
			}})
		}
	}
	f := &fakePromQL{t: t, series: series, limit: 10}
	c, peak := newPeakFake(t, f, 2)
	qc := NewQueryCache(c, "c1")
	cpuSelector := `node_cpu_seconds_total{"@resource.k8s.cluster.name"="c1"}`

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	run := func(want int, get func() ([]MetricResult, error)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results, err := get()
			assert.NoError(t, err, "a request that held a slot while its shards waited for one would deadlock here")
			assert.Len(t, results, want)
		}()
	}
	for i := 0; i < 3; i++ {
		run(30, func() ([]MetricResult, error) { return c.QueryComplete(ctx, podSelector) })
		run(24, func() ([]MetricResult, error) { return c.QueryComplete(ctx, cpuSelector) })
		run(30, func() ([]MetricResult, error) { return qc.GetWithFilter(ctx, "kube_pod_info", nil) })
	}
	wg.Wait()
	assert.LessOrEqual(t, peak(), 2, "every request of the client must count against its limit")
	assert.Positive(t, countQueries(f.queries(), func(q string) bool { return strings.HasPrefix(q, `count by ("cpu")`) }),
		"the cpu selector must reach the second shard level")
}

func TestQueryComplete_SampleQueryErrorIsReturned(t *testing.T) {
	series := podSeries(2, 3)
	for i := 0; i < 5; i++ {
		s := podSeries(1, 1)[0]
		s.labels["@resource.k8s.pod.name"] = fmt.Sprintf("done-%d", i)
		s.stale = true
		series = append([]fakeSeries{s}, series...)
	}
	f := &fakePromQL{t: t, series: series, limit: 5}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Query().Get("query"), "topk(") {
			http.Error(w, "topk rejected", http.StatusBadRequest)
			return
		}
		f.handler(w, r)
	}))
	t.Cleanup(srv.Close)
	c := newTestClient(srv.URL)
	c.seriesLimit = 5

	_, err := c.QueryComplete(context.Background(), podSelector)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "topk rejected")
	assert.False(t, errors.Is(err, ErrTruncated), "the sample query failed; the result was not found unsplittable: %v", err)
}

func TestIsVectorSelector(t *testing.T) {
	for s, want := range map[string]bool{
		`up`:                     true,
		`kube_pod_info{"a"="b"}`: true,
		`{"__name__"="k8s.pod.cpu.usage","a"="}"}`: true,
		` m{a=~"x|y", b!~".+"} `:                   true,
		`k8s.pod.cpu.usage`:                        false,
		`count(m{a="b"})`:                          false,
		`m{a="b"}[5m]`:                             false,
		`m{a="b"} or n{c="d"}`:                     false,
		`rate(m[5m])`:                              false,
		`m{a="b"} offset 5m`:                       false,
	} {
		assert.Equal(t, want, isVectorSelector(s), s)
	}
}

func TestWithMatcher(t *testing.T) {
	assert.Equal(t, `m{x="1"}`, withMatcher("m", `x="1"`))
	assert.Equal(t, `m{x="1"}`, withMatcher("m{}", `x="1"`))
	assert.Equal(t, `m{a="b",x="1"}`, withMatcher(`m{a="b"}`, `x="1"`))
	assert.Equal(t, `{"__name__"="a.b",x="1"}`, withMatcher(`{"__name__"="a.b",}`, `x="1"`))
}

func TestPackShards(t *testing.T) {
	groups := []shardGroup{{value: "a.b", count: 30}, {value: "c", count: 25}, {value: "", count: 4}, {value: "d", count: 10}, {value: "e", count: 50}}
	shards := packShards("@resource.k8s.node.name", groups, 40)

	total := 0
	for _, s := range shards {
		total += s.want
		assert.LessOrEqual(t, s.want, 50)
	}
	assert.Equal(t, 119, total)
	assert.Contains(t, shards, shard{matcher: `"@resource.k8s.node.name"!~".+"`, want: 4, exact: true})
	assert.Contains(t, shards, shard{matcher: `"@resource.k8s.node.name"="e"`, want: 50, exact: true})
	assert.Contains(t, shards, shard{matcher: `"@resource.k8s.node.name"=~"a\\.b|d"`, want: 40, exact: false})

	var many []shardGroup
	for i := 0; i < 200; i++ {
		many = append(many, shardGroup{value: fmt.Sprintf("ip-10-0-%d-%d.ec2.internal", i/50, i), count: 1})
	}
	for _, s := range packShards("@resource.k8s.node.name", many, 400) {
		value := s.matcher[strings.Index(s.matcher, `"=~"`)+4 : len(s.matcher)-1]
		assert.LessOrEqual(t, len(unescape(value)), maxMatcherValueLen, "the endpoint rejects longer matcher values")
	}
}

func TestQueryCache_ParallelGetWithFilterStaysWithinConcurrencyLimit(t *testing.T) {
	c, peak := newPeakFake(t, &fakePromQL{t: t, series: podSeries(6, 5), limit: 10}, 2)
	qc := NewQueryCache(c, "c1")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ { // more callers than slots, each needing several shard requests
		wg.Add(1)
		go func() {
			defer wg.Done()
			results, err := qc.GetWithFilter(ctx, "kube_pod_info", map[string]string{"@resource.k8s.namespace.name": "default"})
			assert.NoError(t, err, "a call that held a slot while its shards waited for one would deadlock here")
			assert.Len(t, results, 30)
		}()
	}
	wg.Wait()
	assert.LessOrEqual(t, peak(), 2, "shard re-fetches must share the client's concurrency limit")
}
