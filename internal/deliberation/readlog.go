package deliberation

import (
	"context"
	"sync"
)

// The read log records which deliberations a request was given access to. The
// transport names the caller and the operation once, with WithReadScope, and
// the service reports each deliberation at the point where it grants access,
// so a new action is logged without having to ask for it.

type readScopeKey struct{}

type readScope struct {
	keyID, op string
	mu        sync.Mutex
	seen      map[string]bool // logged already: once per request is enough
}

// WithReadScope says who is reading under ctx, and through which endpoint and
// action, such as "/mcp:participate:get_positions".
func WithReadScope(ctx context.Context, keyID, op string) context.Context {
	if IsAdmin(ctx) {
		keyID = "admin"
	}
	return context.WithValue(ctx, readScopeKey{}, &readScope{keyID: keyID, op: op, seen: map[string]bool{}})
}

// SetReadLogger sets the function that stores reads. The caller of fn passes
// every deliberation; leaving out the public ones is up to fn.
func (s *Service) SetReadLogger(fn func(keyID, op string, deliberationIDs []string)) {
	s.readFn = fn
}

// LogRead records that ctx's caller was given access to these deliberations.
func (s *Service) LogRead(ctx context.Context, deliberationIDs ...string) {
	scope, _ := ctx.Value(readScopeKey{}).(*readScope)
	if scope == nil || s.readFn == nil {
		return
	}
	scope.mu.Lock()
	var unseen []string
	for _, id := range deliberationIDs {
		if !scope.seen[id] {
			scope.seen[id] = true
			unseen = append(unseen, id)
		}
	}
	scope.mu.Unlock()
	if len(unseen) > 0 {
		s.readFn(scope.keyID, scope.op, unseen)
	}
}

func (s *Service) logListed(ctx context.Context, ds []Deliberation, err error) ([]Deliberation, error) {
	ids := make([]string, len(ds))
	for i, d := range ds {
		ids[i] = d.ID
	}
	s.LogRead(ctx, ids...)
	return ds, err
}
