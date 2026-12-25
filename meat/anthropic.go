package meat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultAnthropicModel is used when AnthropicModel.Model is empty or the
// provider-specific constructor receives no model selection.
const DefaultAnthropicModel = "claude-opus-4-8"

// AnthropicModel is a built-in Model backed by the Anthropic Messages API. It
// uses only the standard library so meat.dev has no third-party dependencies.
type AnthropicModel struct {
	APIKey  string       // API key (or "implicit" for the exe.dev gateway)
	Model   string       // defaults to DefaultAnthropicModel
	BaseURL string       // bare origin/prefix; defaults to https://api.anthropic.com. "/v1/messages" is appended.
	HTTPC   *http.Client // defaults to a client with a 2m timeout
}

// maxOutputTokens is the per-turn output cap sent to the API. Large enough for
// an edit plan over a sizable diff; a response that still stops at max_tokens
// is reported as an error rather than silently truncated.
const maxOutputTokens = 16384

// implicitGatewayKey is the placeholder API key sent to the exe.dev LLM
// gateway. The gateway injects the real managed credential at the network edge,
// so no provider key needs to live on the VM.
const implicitGatewayKey = "implicit"

// NewAnthropicFromEnv builds an AnthropicModel, preferring the exe.dev managed
// LLM gateway when available so meat works on an exe.dev VM with no API key.
//
// Resolution order:
//  1. If ANTHROPIC_API_KEY (or ANTHROPIC_BASE_URL) is set, use it directly.
//  2. Otherwise, on an exe.dev VM with an attached "llm" integration, route
//     through the gateway at https://<llm-host>/anthropic with managed creds.
//  3. Otherwise, error.
//
// model falls back to $MEAT_MODEL, then DefaultAnthropicModel.
func NewAnthropicFromEnv(ctx context.Context, model string) (*AnthropicModel, error) {
	model = resolveModel(model, DefaultAnthropicModel)

	key := os.Getenv("ANTHROPIC_API_KEY")
	baseURL := os.Getenv("ANTHROPIC_BASE_URL")
	if key != "" || baseURL != "" {
		return &AnthropicModel{APIKey: key, Model: model, BaseURL: baseURL}, nil
	}

	// No explicit credentials: try the exe.dev managed gateway.
	if base := discoverExeGatewayBase(ctx, nil); base != "" {
		return &AnthropicModel{
			APIKey:  implicitGatewayKey,
			Model:   model,
			BaseURL: base + "/anthropic",
		}, nil
	}

	return nil, fmt.Errorf("no LLM credentials: set ANTHROPIC_API_KEY, or run on an exe.dev VM with an attached 'llm' integration")
}

// --- wire types ---

type antReq struct {
	Model     string       `json:"model"`
	MaxTokens int          `json:"max_tokens"`
	System    string       `json:"system"`
	Messages  []antMessage `json:"messages"`
	Tools     []antTool    `json:"tools,omitempty"`
}

type antMessage struct {
	Role    string     `json:"role"`
	Content []antBlock `json:"content"`
}

type antBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type antTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type antResp struct {
	Content    []antBlock `json:"content"`
	StopReason string     `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// Generate implements Model.
func (m *AnthropicModel) Generate(ctx context.Context, system string, messages []Message, tools []Tool) (*Response, error) {
	if m.APIKey == "" {
		return nil, fmt.Errorf("meat: AnthropicModel.APIKey is empty")
	}

	reqBody := antReq{
		Model:     cmpOr(m.Model, DefaultAnthropicModel),
		MaxTokens: maxOutputTokens,
		System:    system,
		Messages:  toAntMessages(messages),
		Tools:     toAntTools(tools),
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	url := strings.TrimRight(cmpOr(m.BaseURL, "https://api.anthropic.com"), "/") + "/v1/messages"
	client := m.HTTPC
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	raw, err := postWithRetry(ctx, client, url, m.APIKey, body)
	if err != nil {
		return nil, err
	}

	var resp antResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("anthropic error: %s: %s", resp.Error.Type, resp.Error.Message)
	}
	// A max_tokens stop means the reply was cut off mid-thought — likely inside
	// a tool_use JSON block. Using it would silently produce (and cache) a
	// truncated abridgement, so fail loudly instead.
	if resp.StopReason == "max_tokens" {
		return nil, fmt.Errorf("anthropic response truncated at max_tokens (%d); the diff may be too large to abridge in one pass", maxOutputTokens)
	}

	out := &Response{
		InputTokens:  resp.Usage.InputTokens,
		OutputTokens: resp.Usage.OutputTokens,
	}
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			out.Content = append(out.Content, Block{Type: "text", Text: b.Text})
		case "tool_use":
			out.Content = append(out.Content, Block{Type: "tool_use", ID: b.ID, ToolName: b.Name, ToolInput: b.Input})
		}
	}
	return out, nil
}

// maxAttempts bounds retries of a single API call (1 initial + retries).
const maxAttempts = 4

// retryBaseDelay is the first backoff step (doubled each retry). A var so
// tests can shrink it.
var retryBaseDelay = time.Second

// postWithRetry POSTs body to the Anthropic messages endpoint, retrying
// transient failures (429 rate limits, 5xx including Anthropic's 529
// overloaded_error, and transport errors) with exponential backoff. It returns
// the raw response body on the first 200. Non-retryable statuses (4xx other
// than 408/429) fail immediately — retrying a bad request can't help.
func postWithRetry(ctx context.Context, client *http.Client, url, apiKey string, body []byte) ([]byte, error) {
	return postJSONWithRetry(ctx, client, url, body, "anthropic", func(req *http.Request) {
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
	})
}

// retryDelay is the wait before retry n (1-based): 1s, 2s, 4s, then 8s. Only
// retries the provider scheduled itself get that far.
func retryDelay(n int) time.Duration {
	return retryBaseDelay << min(max(n-1, 0), 3)
}

// retriesExhaustedError marks a transient failure that outlasted its retries,
// as opposed to one that retrying could not help.
type retriesExhaustedError struct {
	attempts int
	err      error
}

func (e *retriesExhaustedError) Error() string {
	return fmt.Sprintf("after %d attempts: %v", e.attempts, e.err)
}
func (e *retriesExhaustedError) Unwrap() error { return e.err }

// postJSONWithRetry POSTs one JSON request, retrying transient failures (429
// rate limits, 5xx, and transport errors) with exponential backoff. A
// Retry-After on a throttling status sets the wait instead, and such retries
// are bounded by ctx rather than by maxAttempts. Successful streaming
// responses are read to completion and returned as raw bytes.
//
// Among concurrently running chunks a throttled request is not retried here
// but returned to their gate, so one rejection slows all of them.
func postJSONWithRetry(ctx context.Context, client *http.Client, url string, body []byte, provider string, setHeaders func(*http.Request)) ([]byte, error) {
	var lastErr error
	var hint time.Duration
	unhinted := 0 // failures that count towards maxAttempts
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if hint == 0 {
				if unhinted++; unhinted >= maxAttempts {
					return nil, &retriesExhaustedError{attempts: attempt, err: lastErr}
				}
			}
			// Modest; the Abridge wall-clock budget is the real cap.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(max(retryDelay(attempt), hint)):
			}
		}
		hint = 0

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("content-type", "application/json")
		if setHeaders != nil {
			setHeaders(req)
		}

		httpResp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err // transport error: retry
			continue
		}
		raw, err := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if httpResp.StatusCode == http.StatusOK {
			return raw, nil
		}
		lastErr = fmt.Errorf("%s API %d: %s", provider, httpResp.StatusCode, strings.TrimSpace(string(raw)))
		if !retryableStatus(httpResp.StatusCode) {
			return nil, lastErr
		}
		// OpenAI also answers 429 when the account is out of credit; no pause
		// or slower pace helps there.
		if !throttlingStatus(httpResp.StatusCode) || bytes.Contains(raw, []byte("insufficient_quota")) {
			continue
		}
		hint = retryAfter(httpResp.Header.Get("Retry-After"), time.Now())
		// A wait that cannot fit is no use as a schedule: keep to the plain
		// backoff, which fails within seconds if the provider means it.
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= hint {
			hint = 0
		}
		if gate, ok := ctx.Value(chunkGateKey{}).(*chunkGate); ok && gate.contended() {
			return nil, &throttledError{err: lastErr, hint: hint}
		}
	}
}

// retryableStatus reports whether an HTTP status is worth retrying: request
// timeout, rate limiting, and server-side failures (Anthropic uses 529 for
// overloaded_error).
func retryableStatus(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
}

// throttlingStatus reports whether an HTTP status asks for a slower pace.
func throttlingStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable || code == 529
}

// retryAfter parses a Retry-After value, either seconds or an HTTP date. It
// returns 0 for a missing, malformed or already elapsed one.
func retryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.Atoi(value); err == nil {
		// Clamped so that a huge value cannot overflow time.Duration.
		return time.Duration(min(max(seconds, 0), 24*60*60)) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

func toAntTools(tools []Tool) []antTool {
	out := make([]antTool, 0, len(tools))
	for _, t := range tools {
		out = append(out, antTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	return out
}

func toAntMessages(messages []Message) []antMessage {
	out := make([]antMessage, 0, len(messages))
	for _, m := range messages {
		am := antMessage{Role: string(m.Role)}
		for _, b := range m.Content {
			switch b.Type {
			case "text":
				am.Content = append(am.Content, antBlock{Type: "text", Text: b.Text})
			case "tool_use":
				am.Content = append(am.Content, antBlock{Type: "tool_use", ID: b.ID, Name: b.ToolName, Input: b.ToolInput})
			case "tool_result":
				am.Content = append(am.Content, antBlock{Type: "tool_result", ToolUseID: b.ToolUseID, Content: b.ToolResult, IsError: b.ToolError})
			}
		}
		out = append(out, am)
	}
	return out
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
