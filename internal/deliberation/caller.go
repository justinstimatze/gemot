package deliberation

import (
	"context"
	"errors"
)

// ContextKeyIsAdmin is set to true when the caller is the operator: the
// admin secret, dev mode, or the local stdio transport. It is the only
// signal that grants admin access. An empty key ID grants nothing.
type ContextKeyIsAdmin struct{}

// ErrNoCaller is returned when a request carries neither an admin signal
// nor a key ID, so there is no identity to check access against.
var ErrNoCaller = errors.New("access denied: no caller identity")

// WithAdmin marks ctx as acting with admin access.
func WithAdmin(ctx context.Context) context.Context {
	return context.WithValue(ctx, ContextKeyIsAdmin{}, true)
}

// IsAdmin reports whether ctx was explicitly marked as admin.
func IsAdmin(ctx context.Context) bool {
	admin, _ := ctx.Value(ContextKeyIsAdmin{}).(bool)
	return admin
}

// RequireCaller returns ErrNoCaller unless ctx is admin or keyID is set.
func RequireCaller(ctx context.Context, keyID string) error {
	if keyID == "" && !IsAdmin(ctx) {
		return ErrNoCaller
	}
	return nil
}
