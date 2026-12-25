package mcp

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/justinstimatze/gemot/internal/deliberation"
	"github.com/justinstimatze/gemot/internal/store"
)

func TestRunHTTPNeedsASecretWithADatabase(t *testing.T) {
	// Opening does not connect, and startup is all this test reaches.
	db, err := sql.Open("pgx", "postgres://unused@127.0.0.1:1/unused")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for name, tc := range map[string]struct {
		db      *sql.DB
		secret  string
		refused bool
	}{
		"database, no secret":    {db, "", true},
		"database, blank secret": {db, " ", true},
		"database and secret":    {db, "s3cret", false},
		"demo, no secret":        {nil, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GEMOT_API_SECRET", tc.secret)
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			backend := store.NewMemoryStore()
			err := RunHTTP(ctx, deliberation.NewService(backend, nil), backend, tc.db, "127.0.0.1:0", nil)
			if refused := err != nil && strings.Contains(err.Error(), "GEMOT_API_SECRET"); refused != tc.refused {
				t.Errorf("refused=%v (err %v), want %v", refused, err, tc.refused)
			}
		})
	}
}
