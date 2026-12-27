package mcp

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/justinstimatze/gemot/internal/deliberation"
	"github.com/justinstimatze/gemot/internal/store"
)

// Which reads are logged, and under what name, is checked by TestAccessMatrix.

func TestFailedReadLogWriteDoesNotFailTheRead(t *testing.T) {
	f := newMatrixFixture(t).as(t, "creator")
	_, err := f.db.RawDB().Exec(`ALTER TABLE audit_log RENAME TO audit_log_gone`)
	f.must(err)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)

	text, err := f.callA2A("participate", args{"action": "get_positions", "deliberation_id": f.delib})
	if err != nil || !strings.Contains(text, secret) {
		t.Errorf("the read failed with the log table missing: %v %s", err, text)
	}
	if got := logs.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "read log write failed") {
		t.Errorf("the failed write was not logged as an error: %s", got)
	}
}

func TestReadLogRetention(t *testing.T) {
	f := newMatrixFixture(t).as(t, "creator")
	memory := store.NewMemoryStore()
	d := &deliberation.Deliberation{Topic: "t", Visibility: "private"}
	f.must(memory.CreateDeliberation(f.ctx, d))

	for name, s := range map[string]struct {
		store.Backend
		id string
	}{"postgres": {f.db, f.delib}, "memory": {memory, d.ID}} {
		s.LogAuditEvent("k", "", "write", s.id, "")
		s.LogReads("k", "/mcp:x:y", []string{s.id})
		entries := func() int {
			log, err := s.GetAuditLog(s.id, -1)
			f.must(err)
			n := 0
			for _, e := range log {
				if strings.HasPrefix(e["method"], "read:") {
					t.Errorf("%s: GetAuditLog shows reads to participants", name)
				}
				if e["method"] == "write" {
					n++
				}
			}
			return n
		}
		if n, err := s.PurgeReadLog(time.Hour); n != 0 || err != nil {
			t.Errorf("%s: purged %d recent reads, %v", name, n, err)
		}
		if n, err := s.PurgeReadLog(-time.Hour); n != 1 || err != nil {
			t.Errorf("%s: purged %d old reads, want 1, %v", name, n, err)
		}
		if entries() != 1 {
			t.Errorf("%s: the write record did not survive the purge", name)
		}
	}
}

func TestPublicReadsAreNotLogged(t *testing.T) {
	f := newMatrixFixture(t).as(t, "creator")
	if _, err := f.callA2A("deliberation", args{"action": "get", "deliberation_id": f.openDelib}); err != nil {
		t.Fatal(err)
	}
	var n int
	f.must(f.db.RawDB().QueryRow(`SELECT COUNT(*) FROM audit_log WHERE method LIKE 'read:%'`).Scan(&n))
	if n != 0 {
		t.Errorf("reading an open deliberation left %d read records", n)
	}
}
