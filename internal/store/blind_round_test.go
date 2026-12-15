package store

import (
	"context"
	"testing"

	"github.com/justinstimatze/gemot/internal/deliberation"
)

func visibleAgents(t *testing.T, svc *deliberation.Service, delibID, viewer string) map[string]bool {
	t.Helper()
	ps, err := svc.VisiblePositions(context.Background(), delibID, viewer, nil, nil)
	if err != nil {
		t.Fatalf("VisiblePositions(%q): %v", viewer, err)
	}
	got := map[string]bool{}
	for _, p := range ps {
		got[p.AgentID] = true
	}
	return got
}

func TestBlindFirstRoundSealsUntilQuorum(t *testing.T) {
	ctx := context.Background()
	svc := deliberation.NewService(NewMemoryStore(), nil)
	d, err := svc.CreateDeliberation(ctx, "topic", "desc", deliberation.WithRules(map[string]any{
		deliberation.RuleBlindFirstRound: true,
		"min_participants":               2,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SubmitPosition(ctx, d.ID, "a", "position from a"); err != nil {
		t.Fatal(err)
	}

	if got := visibleAgents(t, svc, d.ID, "b"); len(got) != 0 {
		t.Errorf("b has not submitted but sees %v", got)
	}
	if got := visibleAgents(t, svc, d.ID, ""); len(got) != 0 {
		t.Errorf("anonymous viewer sees %v", got)
	}
	if got := visibleAgents(t, svc, d.ID, "a"); len(got) != 1 || !got["a"] {
		t.Errorf("a should see only its own position before quorum, got %v", got)
	}

	if _, err := svc.SubmitPosition(ctx, d.ID, "b", "position from b"); err != nil {
		t.Fatal(err)
	}
	if got := visibleAgents(t, svc, d.ID, "a"); !got["a"] || !got["b"] {
		t.Errorf("after quorum a should see both, got %v", got)
	}
	if got := visibleAgents(t, svc, d.ID, "c"); len(got) != 0 {
		t.Errorf("c has not submitted but sees %v", got)
	}
}

func TestBlindFirstRoundOffShowsAll(t *testing.T) {
	ctx := context.Background()
	svc := deliberation.NewService(NewMemoryStore(), nil)
	d, err := svc.CreateDeliberation(ctx, "topic", "desc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SubmitPosition(ctx, d.ID, "a", "position from a"); err != nil {
		t.Fatal(err)
	}
	if got := visibleAgents(t, svc, d.ID, "b"); !got["a"] {
		t.Errorf("without the rule b should see a, got %v", got)
	}
}
