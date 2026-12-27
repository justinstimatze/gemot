package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/justinstimatze/gemot/internal/deliberation"
	"github.com/justinstimatze/gemot/internal/mcp"
	"github.com/justinstimatze/gemot/internal/payments"
	"github.com/justinstimatze/gemot/internal/store"
)

// stubAnalyzer stands in for the model pipeline: it fails with err, or with
// no err set runs until its context is cancelled.
type stubAnalyzer struct {
	started chan struct{}
	err     error
}

func (a *stubAnalyzer) Analyze(ctx context.Context, _ []deliberation.Position, _ []deliberation.Vote, _ []string) (*deliberation.AnalysisResult, error) {
	close(a.started)
	if a.err != nil {
		return nil, a.err
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func analysisFixture(t *testing.T, a *stubAnalyzer) (*deliberation.Service, *store.DB, *payments.CreditStore, string, string) {
	t.Helper()
	ctx := context.Background()
	db := tempDB(t)
	svc := deliberation.NewService(db, a)
	credits, err := payments.NewCreditStore(db.RawDB())
	if err != nil {
		t.Fatal(err)
	}
	key, err := credits.GenerateKey("refund@example.com", "", "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	d, err := svc.CreateDeliberation(ctx, "refunds", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"a", "b"} {
		if _, err := svc.SubmitPosition(ctx, d.ID, agent, "position of "+agent); err != nil {
			t.Fatal(err)
		}
	}
	return svc, db, credits, key, d.ID
}

// waitJobFailed returns once the run has settled: the job is marked failed
// after any refund.
func waitJobFailed(t *testing.T, db *store.DB, deliberationID string) {
	t.Helper()
	var status string
	for range 200 {
		_ = db.RawDB().QueryRow(`SELECT status FROM jobs WHERE deliberation_id = $1`, deliberationID).Scan(&status)
		if status == "failed" {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("job status %q, want failed", status)
}

func TestAnalysisRefunds(t *testing.T) {
	const cost = 60
	for name, tc := range map[string]struct {
		err  error
		stop func(*testing.T, *deliberation.Service, string)
		want int
	}{
		"cancelled by the caller keeps the charge": {
			stop: func(t *testing.T, svc *deliberation.Service, id string) {
				if err := svc.CancelAnalysis(context.Background(), id); err != nil {
					t.Fatal(err)
				}
			},
			want: 1000 - cost,
		},
		"shutdown refunds": {
			stop: func(_ *testing.T, svc *deliberation.Service, _ string) { svc.DrainAnalyses(0) },
			want: 1000,
		},
		"model failure refunds": {err: errors.New("upstream 500"), want: 1000},
	} {
		t.Run(name, func(t *testing.T) {
			a := &stubAnalyzer{started: make(chan struct{}), err: tc.err}
			svc, db, credits, key, id := analysisFixture(t, a)
			if _, err := credits.Deduct(key, cost); err != nil {
				t.Fatal(err)
			}
			mcp.RunAnalysisAsync(svc, db, credits, id, "", key, cost)
			<-a.started
			if tc.stop != nil {
				tc.stop(t, svc, id)
			}
			waitJobFailed(t, db, id)
			if got, err := credits.GetBalance(key); err != nil || got != tc.want {
				t.Errorf("balance = %d (%v), want %d", got, err, tc.want)
			}
		})
	}
}

// a2aKeyCall posts one request to /a2a with a customer key and returns the raw body.
func a2aKeyCall(t *testing.T, svc *deliberation.Service, db *store.DB, credits *payments.CreditStore, bearer, method string, params map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	limiter := payments.NewRateLimiter(t.Context(), 1000, time.Minute)
	h := mcp.A2AAuthMiddleware("test-secret", credits, limiter, svc, limiter, false)(mcp.A2AHandler(svc, credits, nil, db, nil))
	req := httptest.NewRequest("POST", "/a2a", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Body.String()
}

func TestA2AFailedAnalysisIsRefunded(t *testing.T) {
	a := &stubAnalyzer{started: make(chan struct{}), err: errors.New("upstream 500")}
	svc, db, credits, key, id := analysisFixture(t, a)
	if body := a2aKeyCall(t, svc, db, credits, key, "gemot/analyze", map[string]any{"action": "run", "deliberation_id": id}); !strings.Contains(body, "analysis started") {
		t.Fatalf("run: %s", body)
	}
	waitJobFailed(t, db, id)
	if got, err := credits.GetBalance(key); err != nil || got != 1000 {
		t.Errorf("balance = %d (%v), want 1000", got, err)
	}
}
