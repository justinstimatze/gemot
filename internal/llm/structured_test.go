package llm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

func TestStructuredOutputResendsAnUnusableReplyOnce(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"stance": map[string]any{"type": "string", "enum": []string{"agree", "disagree"}},
			"score":  map[string]any{"type": "integer"},
			"points": map[string]any{"type": "array", "items": map[string]any{
				"type":       "object",
				"properties": map[string]any{"text": map[string]any{"type": "string"}},
				"required":   []string{"text"},
			}},
		},
		"required": []string{"stance", "score", "points"},
	}
	type reply struct{ stop, text string }
	good := reply{"end_turn", `{"stance":"agree","score":3,"points":[{"text":"a"}]}`}
	failed := reply{"schema_enforcement_failed", ""}
	for name, c := range map[string]struct {
		replies []reply // the last one repeats
		calls   int
		wantErr string
	}{
		"answered":             {[]reply{good}, 1, ""},
		"schema failed, then":  {[]reply{failed, good}, 2, ""},
		"cut short, then":      {[]reply{{"schema_enforcement_failed", `{"stance":"ag`}, good}, 2, ""},
		"not JSON, then":       {[]reply{{"end_turn", `Sure!`}, good}, 2, ""},
		"missing field, then":  {[]reply{{"end_turn", `{"stance":"agree","points":[]}`}, good}, 2, ""},
		"nested missing, then": {[]reply{{"end_turn", `{"stance":"agree","score":3,"points":[{}]}`}, good}, 2, ""},
		"wrong enum, then":     {[]reply{{"end_turn", `{"stance":"maybe","score":3,"points":[]}`}, good}, 2, ""},
		"schema failed twice":  {[]reply{failed}, 2, "schema_enforcement_failed"},
		"missing field twice":  {[]reply{{"end_turn", `{"stance":"agree","points":[]}`}}, 2, "reply.score is missing"},
		"refused":              {[]reply{{"refusal", ""}}, 1, "refusal"},
		"max_tokens":           {[]reply{{"max_tokens", `{"stance":`}}, 1, "max_tokens"},
		"context full":         {[]reply{{"model_context_window_exceeded", `{"stance":`}}, 1, "context window"},
		"integer as 3.0":       {[]reply{{"end_turn", `{"stance":"agree","score":3.0,"points":[{"text":"a"}]}`}}, 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			calls, billed := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				r := c.replies[min(calls, len(c.replies)-1)]
				calls++
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"type":"message","role":"assistant","stop_reason":%q,"content":[{"type":"text","text":%q}],"usage":{"input_tokens":7,"output_tokens":3}}`, r.stop, r.text)
			}))
			defer srv.Close()
			client := &Client{
				client:  anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("k")),
				model:   "m",
				OnUsage: func(_ context.Context, in, out int) { billed += in + out },
			}
			var got struct {
				Stance string
				Score  int
				Points []struct{ Text string }
			}
			err := client.StructuredOutput(context.Background(), "s", "p", schema, &got)
			if calls != c.calls || billed != 10*c.calls {
				t.Errorf("calls %d, billed %d tokens; want %d calls, each billed", calls, billed, c.calls)
			}
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Errorf("error %v, want one naming %q", err, c.wantErr)
				}
				if got.Stance != "" {
					t.Errorf("a rejected reply reached the caller: %+v", got)
				}
				return
			}
			if err != nil || got.Stance != "agree" || got.Score != 3 || len(got.Points) != 1 {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}
