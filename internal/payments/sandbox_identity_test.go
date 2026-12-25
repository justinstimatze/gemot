package payments

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// sandboxKeyFor sends one unauthenticated request through the middleware and
// returns the key ID the handler sees.
func sandboxKeyFor(t *testing.T, cfg Config, remoteAddr string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var keyID string
	var admin, sandbox bool
	h := Middleware(ctx, cfg, "admin-secret")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		keyID, _ = r.Context().Value(ContextKeyKeyID{}).(string)
		admin, _ = r.Context().Value(ContextKeyIsAdmin{}).(bool)
		sandbox, _ = r.Context().Value(ContextKeySandbox{}).(bool)
	}))
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{}`))
	req.RemoteAddr = remoteAddr
	h.ServeHTTP(httptest.NewRecorder(), req)
	if admin || !sandbox {
		t.Fatalf("admin=%v sandbox=%v, want an unauthenticated sandbox caller", admin, sandbox)
	}
	return keyID
}

// An unauthenticated caller acts under its own key ID: the same one on every
// connection from its address, and never one shared with another address.
func TestSandboxCallerGetsPerIPKeyID(t *testing.T) {
	for name, cfg := range map[string]Config{
		"bearer only":      {},
		"payments enabled": {Enabled: true, HMACSecret: "admin-secret"},
	} {
		t.Run(name, func(t *testing.T) {
			first := sandboxKeyFor(t, cfg, "203.0.113.5:1111")
			if !strings.HasPrefix(first, "sbx:") || len(first) <= len("sbx:") {
				t.Fatalf("key ID = %q, want a non-empty sbx: key", first)
			}
			if strings.Contains(first, "203.0.113.5") {
				t.Errorf("key ID %q exposes the client address", first)
			}
			if again := sandboxKeyFor(t, cfg, "203.0.113.5:2222"); again != first {
				t.Errorf("same address on a new connection got %q, want %q", again, first)
			}
			if other := sandboxKeyFor(t, cfg, "203.0.113.6:1111"); other == first {
				t.Errorf("two addresses share key ID %q", first)
			}
		})
	}
}
