// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: MIT

package objectscale

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// KwokNodeTaint keeps real workloads off kwok nodes; pods placed there name
// the node directly and tolerate it.
var KwokNodeTaint = corev1.Taint{Key: "kwok.x-k8s.io/node", Value: "fake", Effect: corev1.TaintEffectNoSchedule}

// SeedPod builds fixture pod i, bound to one of the kwok nodes in turn, with
// 20 labels and 5 annotations like the full fixture's pods.
func SeedPod(namespace string, i int, kwokNodes []string) *corev1.Pod {
	labels := map[string]string{"app": fmt.Sprintf("seed-%d", i%50)}
	for l := 1; l < 20; l++ {
		labels[fmt.Sprintf("fixture.example.com/label-%02d", l)] = fmt.Sprintf("value-%d", (i+l)%100)
	}
	annotations := map[string]string{}
	for a := 0; a < 5; a++ {
		annotations[fmt.Sprintf("fixture.example.com/annotation-%d", a)] = fmt.Sprintf("annotation value %d for pod %d", a, i)
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   namespace,
			Name:        fmt.Sprintf("seed-%05d", i),
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			NodeName: kwokNodes[i%len(kwokNodes)],
			Tolerations: []corev1.Toleration{{
				Key: KwokNodeTaint.Key, Operator: corev1.TolerationOpEqual, Value: KwokNodeTaint.Value, Effect: KwokNodeTaint.Effect,
			}},
			Containers: []corev1.Container{{Name: "app", Image: "registry.k8s.io/pause:3.9"}},
		},
	}
}

// retryable reports whether the API server asked the client to back off.
func retryable(err error) bool {
	return apierrors.IsTooManyRequests(err) || apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err)
}

// Backoff retries throttled calls with exponential back-off.
type Backoff struct {
	Initial     time.Duration
	Max         time.Duration
	MaxAttempts int
}

// Do runs fn until it succeeds, fails with an error that is not throttling, or
// runs out of attempts. It returns the number of retries.
func (b Backoff) Do(ctx context.Context, fn func() error) (int, error) {
	delay := b.Initial
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || !retryable(err) || attempt >= b.MaxAttempts {
			return attempt - 1, err
		}
		select {
		case <-ctx.Done():
			return attempt - 1, ctx.Err()
		case <-time.After(delay):
		}
		if delay *= 2; delay > b.Max {
			delay = b.Max
		}
	}
}

// SeedResult is the outcome of creating n objects.
type SeedResult struct {
	Objects     int     `json:"objects"`
	Created     int     `json:"created"`
	Failed      int     `json:"failed"`
	Retries     int64   `json:"retries"`
	Workers     int     `json:"workers"`
	ClientQPS   float32 `json:"clientQps"`
	ClientBurst int     `json:"clientBurst"`
	Duration    string  `json:"duration"`
	PerSecond   float64 `json:"perSecond"`
	FirstError  string  `json:"firstError,omitempty"`
}

// Seed runs create(i) for i in [0, n) on the given number of workers.
func Seed(ctx context.Context, n, workers int, backoff Backoff, create func(ctx context.Context, i int) error) SeedResult {
	res := SeedResult{Objects: n, Workers: workers}
	var created, failed int64
	var retries int64
	var firstErr atomic.Value
	jobs := make(chan int)
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				r, err := backoff.Do(ctx, func() error { return create(ctx, i) })
				atomic.AddInt64(&retries, int64(r))
				if err != nil && !apierrors.IsAlreadyExists(err) {
					atomic.AddInt64(&failed, 1)
					firstErr.CompareAndSwap(nil, err.Error())
					continue
				}
				atomic.AddInt64(&created, 1)
			}
		}()
	}
	for i := 0; i < n; i++ {
		select {
		case jobs <- i:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()
	elapsed := time.Since(start)
	res.Created, res.Failed, res.Retries = int(created), int(failed), retries
	res.Duration = elapsed.Round(10 * time.Millisecond).String()
	if elapsed > 0 {
		res.PerSecond = float64(created) / elapsed.Seconds()
	}
	if v := firstErr.Load(); v != nil {
		res.FirstError = v.(string)
	}
	return res
}
