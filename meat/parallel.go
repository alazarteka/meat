// parallel.go runs the chunks of an oversized diff concurrently.
//
// Chunks are independent agent runs, so nearly all of a chunked run's wall
// clock is spent waiting for one reply at a time. Running them side by side
// changes neither the prompts nor the merge order. The rule everywhere below
// is that company must never fail a run that would have succeeded alone: a
// provider that pushes back slows every chunk down, and a chunk that failed
// while competing with its siblings gets one more run by itself.

package meat

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// defaultChunkWorkers is how many chunks the built-in models run at once.
const defaultChunkWorkers = 8

// contentionWindow is how long after the last overlapping requests a failure
// is still blamed on them. Providers meter tokens per minute, so a burst can
// get a request rejected well after its siblings finished. A var so tests can
// shrink it.
var contentionWindow = time.Minute

// concurrentModel is implemented by models whose Generate may be called from
// several goroutines at once. Any other Model runs its chunks one at a time.
//
// chunkWorkers returns the receiver as well as the limit: an embedder's type
// that embeds a built-in model inherits this method, but its own Generate has
// made no such promise. The returned model then differs from the one in use.
type concurrentModel interface {
	Model
	chunkWorkers() (self Model, n int)
}

func (m *OpenAIModel) chunkWorkers() (Model, int)    { return m, defaultChunkWorkers }
func (m *AnthropicModel) chunkWorkers() (Model, int) { return m, defaultChunkWorkers }

func chunkWorkersFor(model Model) int {
	if cm, ok := model.(concurrentModel); ok {
		if self, n := cm.chunkWorkers(); self == model {
			return n
		}
	}
	return 1
}

// runChunks calls run for every chunk index in [0, n) on up to workers
// goroutines and returns the results in index order. The first error stops the
// rest and is the one returned. All goroutines have exited on return.
func runChunks(ctx context.Context, n, workers int, run func(ctx context.Context, i int, gate *chunkGate) (*Result, error)) ([]*Result, error) {
	results := make([]*Result, n)
	alone := make([]int, 0, n) // chunks to run one at a time, in order
	if workers = min(workers, n); workers <= 1 {
		for i := range n {
			alone = append(alone, i)
		}
	} else {
		poolCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		gate := newChunkGate(workers)
		var (
			wg       sync.WaitGroup
			mu       sync.Mutex // guards next, firstErr and retry
			next     int
			firstErr error
			retry    = make([]bool, n)
		)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					mu.Lock()
					i := next
					next++
					stop := firstErr != nil
					mu.Unlock()
					if stop || i >= n {
						return
					}
					res, err := run(poolCtx, i, gate)
					if err == nil {
						results[i] = res
						continue
					}
					mu.Lock()
					if poolCtx.Err() == nil && maybeContention(err) && gate.contended() {
						retry[i] = true
					} else if firstErr == nil {
						// Recorded before cancel, so a sibling's resulting
						// context.Canceled can never take its place.
						firstErr = err
						cancel()
					}
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
		for i, again := range retry {
			if again {
				alone = append(alone, i)
			}
		}
	}
	for _, i := range alone {
		res, err := run(ctx, i, nil)
		if err != nil {
			return nil, err
		}
		results[i] = res
	}
	return results, nil
}

// maybeContention reports whether err could come from sharing the provider or
// the uplink: a budget or HTTP timeout, or transient failures that outlasted
// every retry.
func maybeContention(err error) bool {
	var exhausted *retriesExhaustedError
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &exhausted)
}

// chunkGate admits the model calls of concurrently running chunks. A rejected
// call pauses all of them and halves how many may be in flight; steady success
// raises the limit again one step at a time. Rejections therefore end: each
// round lowers the limit until calls run alone, where the ordinary bounded
// retries apply, and only completed calls can raise it.
type chunkGate struct {
	mu         sync.Mutex
	max        int
	limit      int
	inFlight   int
	round      int       // bumped by each shrink; one burst shrinks once
	streak     int       // shrinks since the last success, for backoff
	successes  int       // since the limit last changed
	resume     time.Time // no admissions before this
	lastShared time.Time // last moment two calls were in flight
	wake       chan struct{}
}

func newChunkGate(n int) *chunkGate {
	return &chunkGate{max: n, limit: n, wake: make(chan struct{})}
}

type chunkGateKey struct{}

// throttledError is how postJSONWithRetry hands a rejection back to the gate.
type throttledError struct {
	err  error
	hint time.Duration // Retry-After, or 0
}

func (e *throttledError) Error() string { return e.err.Error() }
func (e *throttledError) Unwrap() error { return e.err }

// generate makes one model call that must finish by deadline. A gated call
// first waits its turn, and repeats when the provider throttles it. queued is
// the time lost that way; it is not the chunk's own work, so the caller moves
// the chunk's deadline back by it.
func (g *chunkGate) generate(ctx context.Context, deadline time.Time, call func(context.Context) (*Response, error)) (resp *Response, queued time.Duration, err error) {
	if g == nil {
		ctx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		resp, err = call(ctx)
		return resp, 0, err
	}
	start := time.Now()
	for {
		round, err := g.acquire(ctx)
		if err != nil {
			return nil, time.Since(start), err
		}
		queued = time.Since(start)
		callCtx, cancel := context.WithDeadline(context.WithValue(ctx, chunkGateKey{}, g), deadline.Add(queued))
		resp, err = call(callCtx)
		cancel()
		var throttled *throttledError
		errors.As(err, &throttled)
		g.release(round, throttled, err == nil)
		if throttled == nil {
			return resp, queued, err
		}
	}
}

func (g *chunkGate) acquire(ctx context.Context) (round int, err error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		g.mu.Lock()
		pause := time.Until(g.resume)
		if pause <= 0 && g.inFlight < g.limit {
			g.inFlight++
			if g.inFlight > 1 {
				g.lastShared = time.Now()
			}
			round = g.round
			g.mu.Unlock()
			return round, nil
		}
		wake := g.wake
		g.mu.Unlock()

		var resumed <-chan time.Time
		if pause > 0 {
			resumed = time.After(pause)
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-resumed:
		}
	}
}

func (g *chunkGate) release(round int, throttled *throttledError, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inFlight > 1 {
		g.lastShared = time.Now()
	}
	g.inFlight--
	switch {
	case throttled != nil:
		if round == g.round {
			g.round++
			g.streak++
			g.successes = 0
			g.limit = max(1, g.limit/2)
		}
		if at := time.Now().Add(max(throttled.hint, retryDelay(g.streak))); at.After(g.resume) {
			g.resume = at
		}
	case ok:
		g.streak = 0
		g.successes++
		// Several rounds at this level before probing the next one: a wrong
		// probe costs every chunk a pause.
		if g.limit < g.max && g.successes >= 4*g.limit {
			g.limit++
			g.successes = 0
		}
	}
	close(g.wake)
	g.wake = make(chan struct{})
}

// contended reports whether calls overlapped recently enough to have caused a
// failure seen now.
func (g *chunkGate) contended() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inFlight > 1 || (!g.lastShared.IsZero() && time.Since(g.lastShared) < contentionWindow)
}

// chunkProgress serializes the chunks' status updates. Updates of concurrent
// chunks interleave on one status line, so each also says how many are done.
type chunkProgress struct {
	mu   sync.Mutex
	emit func(string)
	done int
}

func (p *chunkProgress) update(label, msg string, concurrent bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if concurrent {
		label = fmt.Sprintf("%s (%d done)", label, p.done)
	}
	p.emit(label + ": " + msg)
}

func (p *chunkProgress) finished() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done++
}
