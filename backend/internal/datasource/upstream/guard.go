package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/roiding/shadowflow/internal/proxypool"
)

var ErrCircuitOpen = errors.New("upstream circuit is open")

type State string

const (
	StateClosed   State = "closed"
	StateOpen     State = "open"
	StateHalfOpen State = "half-open"
)

type Options struct {
	MaxConcurrency    int
	RatePerSecond     float64
	FailureThreshold  int
	OpenDuration      time.Duration
	RecoverySuccesses int
}

type circuitState struct {
	failures          []time.Time
	openUntil         time.Time
	halfOpenProbe     bool
	halfOpenSuccesses int
}

type Guard struct {
	httpClient *http.Client
	options    Options
	semaphore  chan struct{}
	rateMu     sync.Mutex
	nextSend   time.Time
	mu         sync.Mutex
	circuits   map[string]*circuitState
}

type guardedBody struct {
	io.ReadCloser
	once   sync.Once
	finish func(complete bool, err error)
}

func (b *guardedBody) Read(buffer []byte) (int, error) {
	n, err := b.ReadCloser.Read(buffer)
	if err != nil {
		b.once.Do(func() { b.finish(err == io.EOF, err) })
	}
	return n, err
}

func (b *guardedBody) Close() error {
	err := b.ReadCloser.Close()
	// Closing an unread body abandons the request, but does not prove health.
	b.once.Do(func() { b.finish(false, err) })
	return err
}

func New(httpClient *http.Client, options Options) *Guard {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if options.MaxConcurrency <= 0 {
		options.MaxConcurrency = 4
	}
	if options.RatePerSecond <= 0 {
		options.RatePerSecond = 8
	}
	if options.FailureThreshold <= 0 {
		options.FailureThreshold = 10
	}
	if options.OpenDuration <= 0 {
		options.OpenDuration = 30 * time.Second
	}
	if options.RecoverySuccesses <= 0 {
		options.RecoverySuccesses = 3
	}
	return &Guard{
		httpClient: httpClient, options: options,
		semaphore: make(chan struct{}, options.MaxConcurrency),
		circuits:  make(map[string]*circuitState),
	}
}

func (guard *Guard) Prepare(ctx context.Context, rawURLs ...string) error {
	if preparer, ok := guard.httpClient.Transport.(interface {
		Prepare(context.Context, ...string) error
	}); ok {
		return preparer.Prepare(ctx, rawURLs...)
	}
	return nil
}

func (guard *Guard) PrepareForRequests(ctx context.Context, requestCount, concurrency int, rawURLs ...string) error {
	if requestCount == 0 {
		return ctx.Err()
	}
	if preparer, ok := guard.httpClient.Transport.(interface {
		PrepareForRequests(context.Context, int, int, ...string) error
	}); ok {
		return preparer.PrepareForRequests(ctx, requestCount, concurrency, rawURLs...)
	}
	return guard.Prepare(ctx, rawURLs...)
}

func (g *Guard) Do(ctx context.Context, request *http.Request) (*http.Response, error) {
	if request == nil || request.URL == nil {
		return nil, errors.New("invalid upstream request")
	}
	if preparer, ok := g.httpClient.Transport.(interface {
		EnsurePrepared(context.Context, string) error
	}); ok {
		if err := preparer.EnsurePrepared(ctx, request.URL.String()); err != nil {
			return nil, err
		}
	}
	key := circuitKey(request)
	probe, err := g.acquireProbe(key)
	if err != nil {
		return nil, err
	}
	select {
	case g.semaphore <- struct{}{}:
	case <-ctx.Done():
		g.releaseProbe(key, probe)
		return nil, ctx.Err()
	}
	releaseSlot := func() { <-g.semaphore }
	callerCanceled := func() bool { return ctx.Err() != nil || request.Context().Err() != nil }
	if err := g.waitSend(ctx); err != nil {
		releaseSlot()
		g.releaseProbe(key, probe)
		return nil, err
	}
	response, err := g.httpClient.Do(request)
	if err != nil {
		releaseSlot()
		// Caller cancellation is neutral. A client/transport timeout with a
		// live caller context is still an upstream failure.
		if !callerCanceled() && !errors.Is(err, proxypool.ErrControlPlane) && !errors.Is(err, proxypool.ErrNoProxy) &&
			!errors.Is(err, proxypool.ErrPrewarmIncomplete) {
			g.record(key, false)
		}
		g.releaseProbe(key, probe)
		return nil, err
	}
	healthy := response.StatusCode < http.StatusInternalServerError &&
		response.StatusCode != http.StatusRequestTimeout &&
		response.StatusCode != http.StatusTooEarly &&
		response.StatusCode != http.StatusTooManyRequests &&
		response.StatusCode != http.StatusUnauthorized &&
		response.StatusCode != http.StatusForbidden
	if !healthy {
		_ = response.Body.Close()
		if !callerCanceled() {
			g.record(key, false)
		}
		g.releaseProbe(key, probe)
		releaseSlot()
		return nil, fmt.Errorf("upstream returned HTTP %d", response.StatusCode)
	}
	body := &guardedBody{ReadCloser: response.Body, finish: func(complete bool, readErr error) {
		if !callerCanceled() && (complete || readErr != nil) {
			g.record(key, complete)
		}
		g.releaseProbe(key, probe)
		releaseSlot()
	}}
	response.Body = body
	if body.ReadCloser == http.NoBody {
		body.once.Do(func() { body.finish(true, nil) })
	}
	return response, nil
}

// State reports the most severe state among upstream hosts. Breaker decisions
// are isolated by host so failures on a delayed quote endpoint cannot disable
// collection from an otherwise healthy host.
func (g *Guard) State() State {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	state := StateClosed
	for _, circuit := range g.circuits {
		if !circuit.openUntil.IsZero() && now.Before(circuit.openUntil) {
			return StateOpen
		}
		if !circuit.openUntil.IsZero() {
			state = StateHalfOpen
		}
	}
	return state
}

func circuitKey(request *http.Request) string {
	if request == nil || request.URL == nil {
		return "unknown"
	}
	if request.URL.Host != "" {
		return request.URL.Host
	}
	return "unknown"
}

func (g *Guard) waitSend(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	interval := time.Duration(float64(time.Second) / g.options.RatePerSecond)
	g.rateMu.Lock()
	now := time.Now()
	sendAt := now
	if g.nextSend.After(now) {
		sendAt = g.nextSend
	}
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline && sendAt.After(deadline) {
		g.rateMu.Unlock()
		<-ctx.Done()
		return ctx.Err()
	}
	wait := sendAt.Sub(now)
	reservedNext := sendAt.Add(interval)
	g.nextSend = reservedNext
	g.rateMu.Unlock()

	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		g.rateMu.Lock()
		if g.nextSend.Equal(reservedNext) {
			g.nextSend = sendAt
		}
		g.rateMu.Unlock()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (g *Guard) acquireProbe(key string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	circuit := g.circuits[key]
	if circuit == nil {
		circuit = &circuitState{}
		g.circuits[key] = circuit
	}
	now := time.Now()
	if circuit.openUntil.IsZero() {
		return false, nil
	}
	if now.Before(circuit.openUntil) {
		return false, ErrCircuitOpen
	}
	if circuit.halfOpenProbe {
		return false, ErrCircuitOpen
	}
	circuit.halfOpenProbe = true
	return true, nil
}

func (g *Guard) releaseProbe(key string, probe bool) {
	if !probe {
		return
	}
	g.mu.Lock()
	if circuit := g.circuits[key]; circuit != nil {
		circuit.halfOpenProbe = false
	}
	g.mu.Unlock()
}

func (g *Guard) record(key string, healthy bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	circuit := g.circuits[key]
	if circuit == nil {
		circuit = &circuitState{}
		g.circuits[key] = circuit
	}
	now := time.Now()
	if !circuit.openUntil.IsZero() && now.Before(circuit.openUntil) {
		return
	}
	if healthy {
		if !circuit.openUntil.IsZero() {
			circuit.halfOpenSuccesses++
			if circuit.halfOpenSuccesses >= g.options.RecoverySuccesses {
				resetCircuit(circuit)
			}
			return
		}
		circuit.failures = nil
		return
	}
	if !circuit.openUntil.IsZero() {
		circuit.openUntil = now.Add(g.options.OpenDuration)
		circuit.halfOpenSuccesses = 0
		return
	}
	circuit.failures = append(circuit.failures, now)
	cutoff := now.Add(-time.Minute)
	index := 0
	for index < len(circuit.failures) && circuit.failures[index].Before(cutoff) {
		index++
	}
	circuit.failures = append([]time.Time(nil), circuit.failures[index:]...)
	if len(circuit.failures) >= g.options.FailureThreshold {
		circuit.openUntil = now.Add(g.options.OpenDuration)
		circuit.halfOpenSuccesses = 0
		circuit.failures = nil
	}
}

func resetCircuit(circuit *circuitState) {
	circuit.openUntil = time.Time{}
	circuit.halfOpenSuccesses = 0
	circuit.halfOpenProbe = false
	circuit.failures = nil
}
