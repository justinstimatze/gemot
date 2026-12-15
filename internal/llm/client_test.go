package llm

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIsRetryable(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("connection refused"), false},
		{errors.New("HTTP 429 Too Many Requests"), true},
		{errors.New("HTTP 529 Service Overloaded"), true},
		{errors.New("rate limit exceeded"), true},
		{errors.New("server overloaded"), true},
		{errors.New("insufficient capacity"), true},
		{errors.New("permission denied"), false},
		{errors.New("invalid API key"), false},
	}

	for _, tt := range tests {
		name := "nil"
		if tt.err != nil {
			name = tt.err.Error()
		}
		t.Run(name, func(t *testing.T) {
			got := isRetryable(tt.err)
			if got != tt.want {
				t.Errorf("isRetryable(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestRetryDelay(t *testing.T) {
	// Attempt 0: 2s * 2^0 = 2s
	if d := retryDelay(0); d != 2*time.Second {
		t.Errorf("attempt 0: got %v, want 2s", d)
	}

	// Attempt 1: 2s * 2^1 = 4s
	if d := retryDelay(1); d != 4*time.Second {
		t.Errorf("attempt 1: got %v, want 4s", d)
	}

	// Attempt 3: 2s * 2^3 = 16s
	if d := retryDelay(3); d != 16*time.Second {
		t.Errorf("attempt 3: got %v, want 16s", d)
	}

	// Attempt 10: should be capped at 30s (2s * 2^10 = 2048s >> 30s)
	if d := retryDelay(10); d != 30*time.Second {
		t.Errorf("attempt 10: got %v, want 30s (capped)", d)
	}

	// Very high attempt: still capped at 30s
	if d := retryDelay(100); d != 30*time.Second {
		t.Errorf("attempt 100: got %v, want 30s (capped)", d)
	}
}

func TestAllowedModels(t *testing.T) {
	expected := []string{"claude-sonnet-4-6", "claude-opus-4-6", "claude-haiku-4-5"}
	for _, m := range expected {
		if !AllowedModels[m] {
			t.Errorf("%s should be allowed", m)
		}
	}

	if AllowedModels["gpt-4"] {
		t.Error("gpt-4 should not be allowed")
	}
	if AllowedModels[""] {
		t.Error("empty string should not be allowed")
	}
}

func TestStrictSchemaClosesObjectsAndDropsUnsupportedKeys(t *testing.T) {
	in := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"items": map[string]any{
				"type":     "array",
				"maxItems": 5,
				"minItems": 3,
				"items": map[string]any{
					"type":       "object",
					"properties": map[string]any{"n": map[string]any{"type": "integer", "minimum": 0}},
				},
			},
		},
	}
	raw, err := json.Marshal(StrictSchema(in))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out["additionalProperties"] != false {
		t.Errorf("top object not closed: %v", out)
	}
	arr := out["properties"].(map[string]any)["items"].(map[string]any)
	if _, ok := arr["maxItems"]; ok {
		t.Errorf("maxItems kept: %v", arr)
	}
	if _, ok := arr["minItems"]; ok {
		t.Errorf("minItems > 1 kept: %v", arr)
	}
	inner := arr["items"].(map[string]any)
	if inner["additionalProperties"] != false {
		t.Errorf("nested object not closed: %v", inner)
	}
	if _, ok := inner["properties"].(map[string]any)["n"].(map[string]any)["minimum"]; ok {
		t.Errorf("minimum kept")
	}
	if _, ok := in["additionalProperties"]; ok {
		t.Errorf("input schema was mutated")
	}
}

func TestStrictSchemaOrdersPropertiesByRequired(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"subtopics":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"topic_description": map[string]any{"type": "string"},
			"topic_name":        map[string]any{"type": "string"},
			"zzz_extra":         map[string]any{"type": "string"},
		},
		"required": []string{"topic_name", "topic_description", "subtopics"},
	}
	b, err := json.Marshal(StrictSchema(schema))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	name := strings.Index(s, `"topic_name"`)
	desc := strings.Index(s, `"topic_description"`)
	subs := strings.Index(s, `"subtopics"`)
	extra := strings.Index(s, `"zzz_extra"`)
	if !(name < desc && desc < subs && subs < extra) {
		t.Errorf("properties not in required order: %s", s)
	}
}
