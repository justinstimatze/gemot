package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

const (
	maxRetries     = 10
	baseRetryDelay = 2 * time.Second
)

// StructuredOutputFunc is the signature for structured LLM calls.
// Used by analysis code and can be replaced for testing.
type StructuredOutputFunc func(ctx context.Context, system, prompt string, schema map[string]any, target any) error

// UsageCallback is called after each LLM call with the request context and token counts.
type UsageCallback func(ctx context.Context, inputTokens, outputTokens int)

// ContextKeyModel overrides the model for a specific analysis run.
// If set in the context, it takes precedence over the client's default model.
type ContextKeyModel struct{}

// ContextKeyTemperature overrides the sampling temperature for a specific
// request. Anthropic's default is 1.0; calibration runs set 0 so per-call
// variance doesn't drown out the rates being measured. Only models in
// samplingModels accept it; for the rest it is not sent.
type ContextKeyTemperature struct{}

// DefaultModel is the analysis model used when GEMOT_MODEL is unset.
const DefaultModel = "claude-sonnet-5-6"

// ClassifyModel screens position content.
const ClassifyModel = "claude-haiku-5-5"

// AllowedModels is the set of models agents can request. The 4.x models stay
// accepted so existing callers that name one keep working.
var AllowedModels = map[string]bool{
	"claude-sonnet-5-6": true,
	"claude-sonnet-5-5": true,
	"claude-opus-5-5":   true,
	"claude-haiku-5-5":  true,
	"claude-sonnet-4-6": true,
	"claude-opus-4-6":   true,
	"claude-haiku-4-5":  true,
}

// AllowedModelList returns AllowedModels as a sorted, comma-separated string
// for error messages.
func AllowedModelList() string {
	names := make([]string, 0, len(AllowedModels))
	for m := range AllowedModels {
		names = append(names, m)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// samplingModels accept a non-default temperature. Claude 4.7 and later
// models reject one with a 400.
var samplingModels = map[string]bool{
	"claude-sonnet-4-6": true,
	"claude-opus-4-6":   true,
	"claude-haiku-4-5":  true,
}

type Client struct {
	client  anthropic.Client
	model   string
	OnUsage UsageCallback // optional: called after each API call
}

func NewClient(apiKey, model string) *Client {
	return &Client{
		client: anthropic.NewClient(option.WithAPIKey(apiKey)),
		model:  model,
	}
}

// API semaphores: background (batch/experiment) and interactive (user-facing panels).
// Background gets 7 slots; interactive gets 3 reserved + can use background slots.
// Total concurrent calls stays at 10; interactive work won't starve behind batch jobs.
var bgSemaphore = make(chan struct{}, 7)
var interactiveSemaphore = make(chan struct{}, 3)

// ContextKeyInteractive marks a request as user-facing (expert panel, sandbox).
type ContextKeyInteractive struct{}

// acquireSemaphore blocks until a slot is available. Interactive callers try their
// reserved pool first, then fall back to the background pool. Background callers
// only use the background pool.
func acquireSemaphore(ctx context.Context) (release func(), err error) {
	if interactive, _ := ctx.Value(ContextKeyInteractive{}).(bool); interactive {
		// Try interactive pool first (non-blocking), then background pool
		select {
		case interactiveSemaphore <- struct{}{}:
			return func() { <-interactiveSemaphore }, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			// Interactive pool full, fall back to background
		}
	}
	select {
	case bgSemaphore <- struct{}{}:
		return func() { <-bgSemaphore }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// isRetryable returns true for errors that should be retried with backoff.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "429") ||
		strings.Contains(s, "529") ||
		strings.Contains(s, "rate") ||
		strings.Contains(s, "overloaded") ||
		strings.Contains(s, "capacity")
}

// retryDelay returns the delay before the nth retry (exponential backoff, capped at 30s).
func retryDelay(attempt int) time.Duration {
	const maxDelay = 30 * time.Second
	if attempt > 4 { // 2s * 2^4 = 32s > 30s cap, so anything above 4 is always capped
		return maxDelay
	}
	delay := baseRetryDelay * time.Duration(math.Pow(2, float64(attempt)))
	if delay > maxDelay {
		delay = maxDelay
	}
	return delay
}

// StructuredOutput sends a prompt and parses the response into the target type,
// with the schema enforced by the API's structured outputs
// (output_config.format) and checked again here: since Sonnet 5.6 the API can
// stop with schema_enforcement_failed, a 200 whose text is empty or cut short.
// The same request can succeed the next time, so it is sent once more. A
// refusal, a full max_tokens or a full context window would most likely repeat,
// so those are not.
func (c *Client) StructuredOutput(ctx context.Context, system, prompt string, schema map[string]any, target any) error {
	// Allow per-request model override via context
	model := c.model
	if override, ok := ctx.Value(ContextKeyModel{}).(string); ok && override != "" {
		model = override
	}

	params := anthropic.MessageNewParams{
		Model: model,
		// Room for adaptive thinking ahead of the JSON answer.
		MaxTokens: 16000,
		System: []anthropic.TextBlockParam{
			// Cache the system prefix. The analysis pipeline fires many
			// StructuredOutput calls that share the same (large) instruction
			// prefix and vary only in the user prompt, so a cache breakpoint
			// here turns repeated full-price input into 0.1x cache reads.
			{Text: system, CacheControl: anthropic.CacheControlEphemeralParam{}},
		},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(prompt)),
		},
		OutputConfig: anthropic.OutputConfigParam{
			Format: anthropic.JSONOutputFormatParam{Schema: StrictSchema(schema)},
		},
	}
	if temp, ok := ctx.Value(ContextKeyTemperature{}).(float64); ok && samplingModels[model] {
		params.Temperature = anthropic.Float(temp)
	}

	var err error
	for try := 1; try <= 2; try++ {
		var resp *anthropic.Message
		if resp, err = c.send(ctx, params); err != nil {
			return err
		}
		switch resp.StopReason {
		case anthropic.StopReasonRefusal:
			return fmt.Errorf("model declined the request (stop_reason refusal)")
		case anthropic.StopReasonMaxTokens:
			return fmt.Errorf("response hit max_tokens before the JSON was complete")
		case anthropic.StopReasonModelContextWindowExceeded:
			return fmt.Errorf("response filled the context window before the JSON was complete")
		}
		var reply []byte
		if reply, err = structuredReply(resp, schema); err == nil {
			return json.Unmarshal(reply, target)
		}
		slog.Warn("LLM reply unusable", "try", try, "max_tries", 2, "error", err)
	}
	return fmt.Errorf("no usable structured output after 2 tries: %w", err)
}

// send makes one structured call and reports its token usage. Retries on rate
// limit errors. The API semaphore is released before retry sleeps to avoid
// starvation.
func (c *Client) send(ctx context.Context, params anthropic.MessageNewParams) (*anthropic.Message, error) {
	var resp *anthropic.Message
	var lastErr error
	var attempts int
	for attempt := 0; attempt <= maxRetries; attempt++ {
		attempts = attempt

		// Acquire API slot (blocks if all slots are in flight).
		// Interactive callers get priority via reserved slots.
		lastErr = func() error {
			release, err := acquireSemaphore(ctx)
			if err != nil {
				return err
			}
			defer release()
			resp, lastErr = c.client.Messages.New(ctx, params)
			return lastErr
		}()

		if lastErr == nil {
			break
		}
		if !isRetryable(lastErr) {
			return nil, fmt.Errorf("API call failed: %w", lastErr)
		}
		// Retryable error — log and sleep without holding the semaphore
		slog.Warn("LLM retry", "attempt", attempt+1, "max_retries", maxRetries, "error", lastErr)

		delay := retryDelay(attempt)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if lastErr != nil {
		slog.Error("LLM call failed", "retries", maxRetries, "error", lastErr)
		return nil, fmt.Errorf("API call failed after %d retries: %w", maxRetries, lastErr)
	}
	if attempts > 0 {
		slog.Info("LLM call succeeded after retries", "retries", attempts)
	}

	// Report token usage if callback is set
	if c.OnUsage != nil {
		c.OnUsage(ctx, int(resp.Usage.InputTokens), int(resp.Usage.OutputTokens))
	}
	slog.Debug("llm_usage", "kind", "structured",
		"input", resp.Usage.InputTokens, "output", resp.Usage.OutputTokens,
		"cache_read", resp.Usage.CacheReadInputTokens, "cache_write", resp.Usage.CacheCreationInputTokens)

	return resp, nil
}

// structuredReply returns the reply's JSON once it is known to match schema. It
// is encoded again on the way out, so an integer written 3.0, which the schema
// allows, decodes into a Go int.
func structuredReply(resp *anthropic.Message, schema map[string]any) ([]byte, error) {
	if resp.StopReason != anthropic.StopReasonEndTurn {
		return nil, fmt.Errorf("incomplete reply (stop_reason %s)", resp.StopReason)
	}
	for _, block := range resp.Content {
		if block.Type != "text" {
			continue
		}
		var value any
		if err := json.Unmarshal([]byte(block.AsText().Text), &value); err != nil {
			return nil, fmt.Errorf("reply is not JSON: %w", err)
		}
		if err := checkSchema(value, schema); err != nil {
			return nil, err
		}
		return json.Marshal(value)
	}
	return nil, fmt.Errorf("no text block in response")
}

// checkSchema reports the first place value departs from schema's types,
// required fields or enums. Bounds are left to the callers, as StrictSchema
// leaves them. Errors name the field and never its value, which may be a
// participant's words.
func checkSchema(value any, schema map[string]any) error {
	// Callers write schemas with typed slices ([]string, []map[string]any), so
	// compare against the plain JSON form.
	buf, err := json.Marshal(schema)
	if err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	var plain map[string]any
	if err := json.Unmarshal(buf, &plain); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	return checkNode(value, plain, "reply")
}

func checkNode(value any, schema map[string]any, path string) error {
	switch t := schema["type"].(type) {
	case string:
		if !hasType(value, t) {
			return fmt.Errorf("%s is not of type %s", path, t)
		}
	case []any:
		if !slices.ContainsFunc(t, func(one any) bool { s, _ := one.(string); return hasType(value, s) }) {
			return fmt.Errorf("%s has none of its allowed types", path)
		}
	}
	if enum, ok := schema["enum"].([]any); ok && !slices.ContainsFunc(enum, func(e any) bool { return reflect.DeepEqual(e, value) }) {
		return fmt.Errorf("%s is not one of its allowed values", path)
	}
	switch v := value.(type) {
	case map[string]any:
		required, _ := schema["required"].([]any)
		for _, k := range required {
			if name, _ := k.(string); name != "" {
				if _, ok := v[name]; !ok {
					return fmt.Errorf("%s.%s is missing", path, name)
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		for name, sub := range props {
			field, present := v[name]
			node, ok := sub.(map[string]any)
			if !present || !ok {
				continue
			}
			if err := checkNode(field, node, path+"."+name); err != nil {
				return err
			}
		}
	case []any:
		items, ok := schema["items"].(map[string]any)
		if !ok {
			return nil
		}
		for i, item := range v {
			if err := checkNode(item, items, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasType(value any, name string) bool {
	switch name {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number":
		_, ok := value.(float64)
		return ok
	case "integer":
		f, ok := value.(float64)
		return ok && f == math.Trunc(f)
	case "null":
		return value == nil
	}
	return true // a type this checker doesn't know
}

// unsupportedSchemaKeys are JSON Schema keywords structured outputs rejects.
var unsupportedSchemaKeys = []string{
	"maxItems", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum",
	"minLength", "maxLength", "multipleOf",
}

// StrictSchema returns a copy of schema that structured outputs accepts:
// every object gets additionalProperties false, and keywords the API does
// not support are dropped. A dropped bound stays in the prompt's own
// wording, so the model still sees it.
func StrictSchema(schema map[string]any) map[string]any {
	out, _ := strictNode(schema).(map[string]any)
	return out
}

func strictNode(v any) any {
	switch n := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(n)+1)
		for k, val := range n {
			m[k] = strictNode(val)
		}
		for _, k := range unsupportedSchemaKeys {
			delete(m, k)
		}
		if mi, ok := m["minItems"]; ok {
			if f, ok := toFloat(mi); ok && f > 1 {
				delete(m, "minItems")
			}
		}
		if t, _ := m["type"].(string); t == "object" {
			m["additionalProperties"] = false
			if props, ok := m["properties"].(map[string]any); ok {
				m["properties"] = orderProperties(props, m["required"])
			}
		}
		return m
	case []any:
		out := make([]any, len(n))
		for i, val := range n {
			out[i] = strictNode(val)
		}
		return out
	case []map[string]any:
		out := make([]any, len(n))
		for i, val := range n {
			out[i] = strictNode(val)
		}
		return out
	default:
		return v
	}
}

// orderedProperties marshals a schema's properties in a fixed order. The
// model writes structured output in property order, and a Go map marshals
// its keys alphabetically, which can put a list ahead of the name it
// belongs to (subtopics before topic_name). Writing the required fields in
// the order the schema lists them keeps the model's answer in the order the
// prompt asks for it.
type orderedProperties struct {
	keys   []string
	values map[string]any
}

func (o orderedProperties) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		vb, err := json.Marshal(o.values[k])
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// orderProperties lists the required fields first, in their required order,
// then any other properties alphabetically.
func orderProperties(props map[string]any, required any) orderedProperties {
	var req []string
	switch r := required.(type) {
	case []string:
		req = r
	case []any:
		for _, v := range r {
			if s, ok := v.(string); ok {
				req = append(req, s)
			}
		}
	}
	seen := map[string]bool{}
	keys := make([]string, 0, len(props))
	for _, k := range req {
		if _, ok := props[k]; ok && !seen[k] {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	rest := make([]string, 0, len(props))
	for k := range props {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return orderedProperties{keys: append(keys, rest...), values: props}
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// Classify sends a short prompt and returns the text response.
// Uses Haiku for speed and cost. Retries on rate limit errors.
// The API semaphore is released before retry sleeps to avoid starvation.
func (c *Client) Classify(ctx context.Context, system, prompt string) (string, error) {
	params := anthropic.MessageNewParams{
		Model:     ClassifyModel,
		MaxTokens: 100,
		// A one-word verdict needs no reasoning, and thinking would spend
		// the 100-token budget before the answer.
		Thinking: anthropic.ThinkingConfigParamUnion{OfDisabled: &anthropic.ThinkingConfigDisabledParam{}},
		System: []anthropic.TextBlockParam{
			{Text: system, CacheControl: anthropic.CacheControlEphemeralParam{}},
		},
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(prompt)),
		},
	}

	var resp *anthropic.Message
	var lastErr error
	var attempts int
	for attempt := 0; attempt <= maxRetries; attempt++ {
		attempts = attempt

		// Acquire API slot — interactive callers get priority via reserved slots
		lastErr = func() error {
			release, err := acquireSemaphore(ctx)
			if err != nil {
				return err
			}
			defer release()
			resp, lastErr = c.client.Messages.New(ctx, params)
			return lastErr
		}()

		if lastErr == nil {
			break
		}
		if !isRetryable(lastErr) {
			return "", fmt.Errorf("classify API call failed: %w", lastErr)
		}
		// Retryable error — log and sleep without holding the semaphore
		slog.Warn("LLM classify retry", "attempt", attempt+1, "max_retries", maxRetries, "error", lastErr)

		delay := retryDelay(attempt)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if lastErr != nil {
		slog.Error("LLM classify failed", "retries", maxRetries, "error", lastErr)
		return "", fmt.Errorf("classify API call failed after %d retries: %w", maxRetries, lastErr)
	}
	if attempts > 0 {
		slog.Info("LLM classify succeeded after retries", "retries", attempts)
	}

	if c.OnUsage != nil {
		c.OnUsage(ctx, int(resp.Usage.InputTokens), int(resp.Usage.OutputTokens))
	}
	slog.Debug("llm_usage", "kind", "classify",
		"input", resp.Usage.InputTokens, "output", resp.Usage.OutputTokens,
		"cache_read", resp.Usage.CacheReadInputTokens, "cache_write", resp.Usage.CacheCreationInputTokens)

	for _, block := range resp.Content {
		if block.Type == "text" {
			return block.AsText().Text, nil
		}
	}
	return "", fmt.Errorf("no text block in response")
}
