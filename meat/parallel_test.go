package meat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// poolModel is a scripted Model that opts in to n concurrent chunks. generate
// sees the chunk's user prompt.
type poolModel struct {
	n        int
	generate func(ctx context.Context, prompt string) (*Response, error)
}

func (m *poolModel) chunkWorkers() (Model, int) { return m, m.n }
func (m *poolModel) Generate(ctx context.Context, _ string, messages []Message, _ []Tool) (*Response, error) {
	return m.generate(ctx, messages[0].Content[0].Text)
}

// chunkedFixture splits into n one-file chunks and returns the diff and the
// file names, in order.
func chunkedFixture(t *testing.T, n int) (string, []string) {
	t.Helper()
	t.Cleanup(setSingleRunBudget(t, 400))
	var diff strings.Builder
	var names []string
	for i := range n {
		names = append(names, fmt.Sprintf("file%02d.go", i))
		diff.WriteString(fileSection(names[i], 10))
	}
	return diff.String(), names
}

func fileOf(t *testing.T, prompt string, names []string) int {
	for i, name := range names {
		if strings.Contains(prompt, name) {
			return i
		}
	}
	t.Errorf("prompt names no fixture file")
	return 0
}

func submitEverything(summary string) *Response {
	r := assistant(toolUse("s", "submit", submission{
		Remove: []lineRange{}, Replace: []lineReplacement{}, Fold: []lineFold{}, Summary: summary,
	}))
	r.InputTokens, r.OutputTokens = 10, 1
	return r
}

func setVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// checkNoGoroutineLeak fails if goroutines outlive the test body.
func checkNoGoroutineLeak(t *testing.T) {
	t.Helper()
	before := runtime.NumGoroutine()
	t.Cleanup(func() {
		for range 200 {
			if runtime.NumGoroutine() <= before {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Errorf("goroutines: %d before, %d after", before, runtime.NumGoroutine())
	})
}

// TestParallelChunks_MergeMatchesSequential: chunks that finish in reverse
// order still merge exactly as a sequential run does, and Progress calls
// never overlap.
func TestParallelChunks_MergeMatchesSequential(t *testing.T) {
	checkNoGoroutineLeak(t)
	const n = 6
	diff, names := chunkedFixture(t, n)
	run := func(m Model) (*Result, []string) {
		var msgs []string
		var inProgress atomic.Int32
		res, err := Abridge(context.Background(), m, Request{UnifiedDiff: diff, Progress: func(s string) {
			if inProgress.Add(1) != 1 {
				t.Error("Progress called concurrently")
			}
			msgs = append(msgs, s)
			inProgress.Add(-1)
		}})
		if err != nil {
			t.Fatal(err)
		}
		return res, msgs
	}
	summary := func(prompt string) string { return fmt.Sprintf("Changes file %d.", fileOf(t, prompt, names)) }

	want, _ := run(&poolModel{n: 1, generate: func(_ context.Context, prompt string) (*Response, error) {
		return submitEverything(summary(prompt)), nil
	}})

	done := make([]chan struct{}, n+1)
	for i := range done {
		done[i] = make(chan struct{})
	}
	close(done[n])
	got, msgs := run(&poolModel{n: n, generate: func(_ context.Context, prompt string) (*Response, error) {
		i := fileOf(t, prompt, names)
		<-done[i+1] // the next chunk answers first
		close(done[i])
		return submitEverything(summary(prompt)), nil
	}})
	if *got != *want {
		t.Errorf("concurrent result differs from sequential;\ngot:\n%+v\nwant:\n%+v", got, want)
	}
	if want.SmartDiff != diff || want.InputTokens != 10*n {
		t.Errorf("sequential result is not the whole diff: %+v", want)
	}
	for _, msg := range msgs[1:] {
		if !strings.HasPrefix(msg, "chunk ") || !strings.Contains(msg, " done): ") {
			t.Errorf("progress %q does not name its chunk and the done count", msg)
		}
	}
}

// TestParallelChunks_BoundedWorkers: the bound is reached and never exceeded.
func TestParallelChunks_BoundedWorkers(t *testing.T) {
	diff, _ := chunkedFixture(t, 9)
	var inFlight, peak atomic.Int32
	var calls atomic.Int32
	full := make(chan struct{})
	m := &poolModel{n: 3, generate: func(context.Context, string) (*Response, error) {
		now := inFlight.Add(1)
		defer inFlight.Add(-1)
		for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
		}
		if calls.Add(1) == 3 {
			close(full)
		}
		<-full
		return submitEverything("Changes files."), nil
	}}
	if _, err := Abridge(context.Background(), m, Request{UnifiedDiff: diff}); err != nil {
		t.Fatal(err)
	}
	if peak.Load() != 3 || calls.Load() != 9 {
		t.Errorf("peak = %d, calls = %d; want 3 and 9", peak.Load(), calls.Load())
	}
}

// TestParallelChunks_OptIn: only the built-in models themselves opt in. A type
// that embeds one inherits the method but has not vouched for its own Generate.
func TestParallelChunks_OptIn(t *testing.T) {
	type wrapper struct{ *OpenAIModel }
	for _, tc := range []struct {
		name  string
		model Model
		want  int
	}{
		{"openai", &OpenAIModel{}, defaultChunkWorkers},
		{"anthropic", &AnthropicModel{}, defaultChunkWorkers},
		{"other", &scriptedModel{}, 1},
		{"embedding pointer", &wrapper{&OpenAIModel{}}, 1},
		{"embedding value", wrapper{&OpenAIModel{}}, 1},
	} {
		if got := chunkWorkersFor(tc.model); got != tc.want {
			t.Errorf("%s: workers = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestParallelChunks_FirstErrorCancelsSiblings: the failing chunk is the one
// reported, its siblings are canceled, and no further chunk starts.
func TestParallelChunks_FirstErrorCancelsSiblings(t *testing.T) {
	checkNoGoroutineLeak(t)
	diff, names := chunkedFixture(t, 8)
	boom := errors.New("bad request")
	var started sync.WaitGroup
	started.Add(3)
	var calls atomic.Int32
	m := &poolModel{n: 3, generate: func(ctx context.Context, prompt string) (*Response, error) {
		calls.Add(1)
		started.Done()
		if fileOf(t, prompt, names) == 2 {
			started.Wait()
			return nil, boom
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	_, err := Abridge(context.Background(), m, Request{UnifiedDiff: diff})
	if !errors.Is(err, boom) || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "chunk 3/8") {
		t.Errorf("err = %v, want chunk 3/8's own error", err)
	}
	if calls.Load() != 3 {
		t.Errorf("calls = %d, want only the 3 already running", calls.Load())
	}
}

// TestParallelChunks_CallerContext: cancellation and deadline end a run that
// would otherwise block for ever, and keep their identity.
func TestParallelChunks_CallerContext(t *testing.T) {
	checkNoGoroutineLeak(t)
	diff, _ := chunkedFixture(t, 5)
	block := func(ctx context.Context) (*Response, error) { <-ctx.Done(); return nil, ctx.Err() }

	ctx, cancel := context.WithCancel(context.Background())
	m := &poolModel{n: 3, generate: func(ctx context.Context, _ string) (*Response, error) { cancel(); return block(ctx) }}
	if _, err := Abridge(ctx, m, Request{UnifiedDiff: diff}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	m.generate = func(ctx context.Context, _ string) (*Response, error) { return block(ctx) }
	if _, err := Abridge(ctx, m, Request{UnifiedDiff: diff}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
}

// TestParallelChunks_ContentionGetsSoloRun: a chunk that runs out of time next
// to its siblings is run again alone before the whole run is failed.
func TestParallelChunks_ContentionGetsSoloRun(t *testing.T) {
	diff, names := chunkedFixture(t, 4)
	var mu sync.Mutex
	runs := map[int]int{}
	inFlight := 0
	var both sync.WaitGroup
	both.Add(4)
	fails := 1
	m := &poolModel{n: 4, generate: func(_ context.Context, prompt string) (*Response, error) {
		i := fileOf(t, prompt, names)
		mu.Lock()
		runs[i]++
		first := runs[i] == 1
		fail := i == 1 && runs[i] <= fails
		inFlight++
		if !first && inFlight != 1 {
			t.Error("second run had company")
		}
		mu.Unlock()
		defer func() { mu.Lock(); inFlight--; mu.Unlock() }()
		if first {
			both.Done()
			both.Wait()
		}
		if fail {
			return nil, fmt.Errorf("slow uplink: %w", context.DeadlineExceeded)
		}
		return submitEverything("Changes files."), nil
	}}
	res, err := Abridge(context.Background(), m, Request{UnifiedDiff: diff})
	if err != nil {
		t.Fatal(err)
	}
	if res.SmartDiff != diff || runs[1] != 2 || runs[0] != 1 {
		t.Errorf("runs = %v, output matches = %v", runs, res.SmartDiff == diff)
	}

	// Failing alone as well is a real failure.
	runs, fails = map[int]int{}, 2
	both.Add(4)
	if _, err := Abridge(context.Background(), m, Request{UnifiedDiff: diff}); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "chunk 2/4") {
		t.Errorf("err = %v, want chunk 2/4's deadline", err)
	}
	if runs[1] != 2 {
		t.Errorf("chunk 2 ran %d times, want 2", runs[1])
	}
}

// TestParallelChunks_SoloRunKeepsFirstRunUsage: tokens spent before a chunk
// failed beside its siblings are still reported after its second run succeeds.
func TestParallelChunks_SoloRunKeepsFirstRunUsage(t *testing.T) {
	diff, names := chunkedFixture(t, 2)
	var mu sync.Mutex
	calls := map[int]int{}
	var both sync.WaitGroup
	both.Add(2)
	m := &poolModel{n: 2, generate: func(_ context.Context, prompt string) (*Response, error) {
		i := fileOf(t, prompt, names)
		mu.Lock()
		calls[i]++
		call := calls[i]
		mu.Unlock()
		if call == 1 {
			both.Done()
			both.Wait() // the calls overlap, so a later failure is contention
			if i == 0 {
				return &Response{Content: []Block{textBlock("thinking")}, InputTokens: 100, OutputTokens: 7}, nil
			}
		}
		if i == 0 && call == 2 {
			return nil, fmt.Errorf("slow uplink: %w", context.DeadlineExceeded)
		}
		return submitEverything("Changes files."), nil
	}}
	res, err := Abridge(context.Background(), m, Request{UnifiedDiff: diff})
	if err != nil {
		t.Fatal(err)
	}
	// 100+7 from the failed run, then one 10+1 submit per chunk.
	if calls[0] != 3 || res.InputTokens != 120 || res.OutputTokens != 9 {
		t.Errorf("calls = %v, tokens = %d in, %d out; want 120 in, 9 out", calls, res.InputTokens, res.OutputTokens)
	}
}

// TestChunkGate_QueueingDoesNotSpendBudget: waiting for admission moves the
// chunk's deadline back by exactly that wait.
func TestChunkGate_QueueingDoesNotSpendBudget(t *testing.T) {
	g := newChunkGate(2)
	g.resume = time.Now().Add(60 * time.Millisecond)
	deadline := time.Now().Add(10 * time.Millisecond)
	_, queued, err := g.generate(context.Background(), deadline, func(ctx context.Context) (*Response, error) {
		if err := ctx.Err(); err != nil {
			t.Errorf("call started with a spent budget: %v", err)
		}
		if got, _ := ctx.Deadline(); got.Before(deadline.Add(50 * time.Millisecond)) {
			t.Errorf("deadline moved by %v, want at least the pause", got.Sub(deadline))
		}
		return &Response{}, nil
	})
	if err != nil || queued < 50*time.Millisecond {
		t.Errorf("queued = %v, err = %v", queued, err)
	}
}

// TestChunkGate_ShrinksOncePerBurst: rejections of one burst count once,
// repeated ones reach a single call, and success opens the gate again.
func TestChunkGate_ShrinksOncePerBurst(t *testing.T) {
	setVar(t, &retryBaseDelay, 0)
	g := newChunkGate(8)
	burst := func(n int) {
		var rounds []int
		for range n {
			round, err := g.acquire(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			rounds = append(rounds, round)
		}
		for _, round := range rounds {
			g.release(round, &throttledError{err: errors.New("429")}, false)
		}
	}
	var limits []int
	for range 4 {
		burst(g.limit)
		limits = append(limits, g.limit)
	}
	if !slices.Equal(limits, []int{4, 2, 1, 1}) {
		t.Errorf("limits after each burst = %v, want 4 2 1 1", limits)
	}
	for range 200 {
		round, _ := g.acquire(context.Background())
		g.release(round, nil, true)
	}
	if g.limit != 8 {
		t.Errorf("limit after steady success = %d, want 8", g.limit)
	}
}

// chunkServer answers every request with a submit, after admit has had the
// chance to reject it. It returns a built-in model pointed at it.
func chunkServer(t *testing.T, admit func(w http.ResponseWriter, body string) bool) *AnthropicModel {
	m, _ := antServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !admit(w, string(body)) {
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"content": []any{map[string]any{"type": "tool_use", "id": "s", "name": "submit", "input": map[string]any{
				"remove": []any{}, "replace": []any{}, "fold": []any{}, "summary": "Changes files."}}},
			"stop_reason": "tool_use",
			"usage":       map[string]int{"input_tokens": 10, "output_tokens": 5},
		})
	})
	return m
}

// TestParallelChunks_ConcurrencyLimitedProvider: a provider that serves one
// request at a time, and says nothing about when to come back, works
// sequentially and must work concurrently.
func TestParallelChunks_ConcurrencyLimitedProvider(t *testing.T) {
	diff, _ := chunkedFixture(t, 16)
	var inFlight, rejected atomic.Int32
	m := chunkServer(t, func(w http.ResponseWriter, _ string) bool {
		defer inFlight.Add(-1)
		if inFlight.Add(1) > 1 {
			rejected.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			return false
		}
		time.Sleep(2 * time.Millisecond)
		return true
	})
	res, err := Abridge(context.Background(), m, Request{UnifiedDiff: diff})
	if err != nil {
		t.Fatal(err)
	}
	if res.SmartDiff != diff {
		t.Error("output is not the whole diff")
	}
	if rejected.Load() == 0 {
		t.Error("the provider was never contended; the test proves nothing")
	}
}

// TestParallelChunks_RejectionEndsRun: a non-retryable status from one chunk
// reaches the caller at once through the built-in model.
func TestParallelChunks_RejectionEndsRun(t *testing.T) {
	checkNoGoroutineLeak(t)
	diff, names := chunkedFixture(t, 8)
	release := make(chan struct{})
	defer close(release)
	m := chunkServer(t, func(w http.ResponseWriter, body string) bool {
		if strings.Contains(body, names[4]) {
			w.WriteHeader(http.StatusBadRequest)
			return false
		}
		<-release // siblings hang until canceled
		return false
	})
	defer m.HTTPC.CloseIdleConnections()
	_, err := Abridge(context.Background(), m, Request{UnifiedDiff: diff})
	if err == nil || !strings.Contains(err.Error(), "chunk 5/8") || !strings.Contains(err.Error(), "400") {
		t.Errorf("err = %v, want chunk 5/8's 400", err)
	}
}

// TestParallelChunks_PersistentThrottlingEnds: a provider that rejects
// everything fails the run rather than being retried for ever.
func TestParallelChunks_PersistentThrottlingEnds(t *testing.T) {
	setVar(t, &contentionWindow, 20*time.Millisecond)
	diff, _ := chunkedFixture(t, 8)
	for _, body := range []string{`rate_limit_error`, `{"error":{"code":"insufficient_quota"}}`} {
		m := chunkServer(t, func(w http.ResponseWriter, _ string) bool {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, body)
			return false
		})
		_, err := Abridge(context.Background(), m, Request{UnifiedDiff: diff})
		if err == nil || !strings.Contains(err.Error(), "after 4 attempts: anthropic API 429") {
			t.Errorf("%s: err = %v", body, err)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"":                    0,
		"7":                   7 * time.Second,
		" 7 ":                 7 * time.Second,
		"-3":                  0,
		"soon":                0,
		"9223372036854775807": 24 * time.Hour,
		now.Add(9 * time.Second).Format(http.TimeFormat): 9 * time.Second,
		now.Add(-time.Hour).Format(http.TimeFormat):      0,
	} {
		if got := retryAfter(value, now); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", value, got, want)
		}
	}
}

// TestGenerate_HonorsRetryAfter: the hint replaces the shorter backoff and
// such retries are not held to maxAttempts.
func TestGenerate_HonorsRetryAfter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n := calls.Add(1); {
		case n == 1:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.Write(okBody("end_turn"))
		}
	}))
	defer srv.Close()
	setVar(t, &retryBaseDelay, time.Millisecond)
	m := &AnthropicModel{APIKey: "k", BaseURL: srv.URL, HTTPC: srv.Client()}
	start := time.Now()
	if _, err := m.Generate(context.Background(), "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < time.Second {
		t.Errorf("retried after %v, before the provider's 1s", took)
	}
}

// TestGenerate_RetryAfterBeyondDeadline: a wait that cannot fit is ignored, so
// the provider's error is reported after the ordinary attempts instead of a
// bare deadline much later.
func TestGenerate_RetryAfterBeyondDeadline(t *testing.T) {
	m, calls := antServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err := m.Generate(ctx, "", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "after 4 attempts: anthropic API 503") || atomic.LoadInt32(calls) != 4 {
		t.Errorf("err = %v after %d calls", err, atomic.LoadInt32(calls))
	}
}
