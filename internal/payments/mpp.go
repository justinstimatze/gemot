// Package payments implements Stripe MPP (Machine Payments Protocol) for gemot.
// Agents pay per-analyze autonomously via HTTP 402 challenges.
//
// Protocol: draft-ryan-httpauth-payment-01 (Stripe + Tempo, March 2026)
// Spec: https://mpp.dev/overview
package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/justinstimatze/gemot/internal/deliberation"
	"github.com/stripe/stripe-go/v82"
)

type Config struct {
	StripeSecretKey string // Stripe secret key (sk_live_... or sk_test_...)
	StripeProfileID string // Stripe profile ID used as networkId for SPT (profile_... live, profile_test_... sandbox)
	HMACSecret      string // Secret for challenge ID generation
	Realm           string // Protection space (e.g., "gemot.dev")
	PricePerAnalyze int64  // Price in cents (e.g., 50 = $0.50)
	Currency        string // Currency code (default "usd")
	Enabled         bool   // If false, all requests pass through (dev mode)
	// RequireAuth, when true, rejects unauthenticated MCP requests
	// instead of degrading them to the IP-rate-limited sandbox tier.
	// Use for private/self-hosted deployments where anyone reaching
	// the port is already inside the perimeter and the sandbox path
	// is a footgun. Public gemot.dev runs with this false.
	RequireAuth bool
	// DefaultModel is the model an empty ChallengeScope.Model resolves to
	// (see PaymentRequiredError) -- set from the same GEMOT_MODEL value the
	// LLM call layer itself falls back to, so MPP scope binding never
	// silently diverges from what actually gets invoked. Empty means
	// "caller didn't wire this" and PaymentRequiredError uses its own
	// hardcoded last-resort default instead.
	DefaultModel string
}

// ContextKeyAPIKey is the context key for the customer API key set by middleware.
type ContextKeyAPIKey struct{}

// ContextKeyKeyID is the context key for the 8-char key identifier (agent namespace).
type ContextKeyKeyID struct{}

// ContextKeyIsAdmin is set to true when the request uses the admin secret.
// It is the same key the service and store layers check, so there is one
// admin signal across every layer.
type ContextKeyIsAdmin = deliberation.ContextKeyIsAdmin

// ContextKeySandbox is set to true for unauthenticated sandbox connections.
type ContextKeySandbox struct{}

// ContextKeyClientIP carries the real client IP from the middleware down
// to handlers — used by SandboxQuota to throttle per-IP. The middleware
// resolves this via ClientIP(r) which honors Fly-Client-IP /
// X-Forwarded-For headers.
type ContextKeyClientIP struct{}

// SandboxKeyPrefix starts every key ID issued to an unauthenticated caller.
const SandboxKeyPrefix = "sbx:"

// SandboxKeyID derives the key ID an unauthenticated caller acts under, one
// per client IP. It is keyed with the server secret because key IDs appear in
// agent IDs other participants can read, and a plain hash of an IPv4 address
// is easily reversed.
func SandboxKeyID(secret, ip string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("sandbox-key-id|" + ip))
	return SandboxKeyPrefix + hex.EncodeToString(mac.Sum(nil)[:8])
}

// withSandbox marks ctx as an unauthenticated caller from ip.
func withSandbox(ctx context.Context, secret, ip string) context.Context {
	ctx = context.WithValue(ctx, ContextKeySandbox{}, true)
	ctx = context.WithValue(ctx, ContextKeyClientIP{}, ip)
	return context.WithValue(ctx, ContextKeyKeyID{}, SandboxKeyID(secret, ip))
}

// Middleware returns HTTP middleware that implements MPP 402 payment gating.
// It also supports traditional bearer token auth as a fallback.
// If a CreditStore is provided, customer API keys (gmt_...) are validated against it.
func Middleware(ctx context.Context, cfg Config, bearerSecret string, creditStore ...*CreditStore) func(http.Handler) http.Handler {
	var cs *CreditStore
	if len(creditStore) > 0 {
		cs = creditStore[0]
	}
	if cfg.Currency == "" {
		cfg.Currency = "usd"
	}
	if cfg.StripeSecretKey != "" {
		stripe.Key = cfg.StripeSecretKey
	}

	// Rate limit: 30 requests per minute per API key
	limiter := NewRateLimiter(ctx, 30, time.Minute)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// If payments not enabled, fall back to bearer-only auth
			if !cfg.Enabled {
				// Check bearer token
				if bearerSecret != "" {
					auth := r.Header.Get("Authorization")
					token := BearerToken(auth)
					if strings.HasPrefix(auth, "Bearer ") && IsAdminToken(token, bearerSecret) {
						ctx := context.WithValue(r.Context(), ContextKeyIsAdmin{}, true)
						next.ServeHTTP(w, r.WithContext(ctx))
						return
					}
					// Check customer API key
					if strings.HasPrefix(auth, "Bearer ") && cs != nil && strings.HasPrefix(token, "gmt_") {
						if valid, _ := cs.KeyActive(token); valid {
							if !limiter.Allow(token) {
								WriteJSONError(w, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded — max 30 requests per minute", "retry after a short delay")
								return
							}
							ctx := context.WithValue(r.Context(), ContextKeyAPIKey{}, token)
							ctx = context.WithValue(ctx, ContextKeyKeyID{}, KeyID(token))
							next.ServeHTTP(w, r.WithContext(ctx))
							return
						}
					}
				}
				// No auth required in dev mode without bearer secret
				// No rate limit in dev mode — pipelines send 100+ calls/min
				if bearerSecret == "" {
					ctx := context.WithValue(r.Context(), ContextKeyIsAdmin{}, true)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				// Allow unauthenticated MCP connections for sandbox mode,
				// unless RequireAuth is set (private/self-hosted posture).
				if cfg.RequireAuth {
					WriteJSONError(w, http.StatusUnauthorized, "missing_api_key", "Authorization: Bearer gmt_<api_key> required", "add an Authorization: Bearer gmt_<key> header, or get one at /pricing")
					return
				}
				// Rate-limit by IP (30 req/min) AND plumb IP into ctx so
				// downstream handlers can throttle via SandboxQuota.
				ip := ClientIP(r)
				if !limiter.Allow("sandbox:" + ip) {
					WriteJSONError(w, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded for sandbox mode", "retry after a short delay, or get an API key at /pricing")
					return
				}
				next.ServeHTTP(w, r.WithContext(withSandbox(r.Context(), bearerSecret, ip)))
				return
			}

			// Check for bearer token first (API key + credits path)
			auth := r.Header.Get("Authorization")
			if strings.HasPrefix(auth, "Bearer ") {
				token := BearerToken(auth)
				// Admin secret — unlimited access. Deliberately NOT
				// IsAdminToken here: this branch runs when MPP payments are
				// actually enabled (cfg.Enabled), where an empty
				// bearerSecret must mean "no admin bypass exists," not
				// IsAdminToken's dev-mode "empty secret grants admin to
				// everyone" convention — that wildcard is only safe in the
				// !cfg.Enabled (demo-mode) branch above, which is guarded
				// by its own explicit bearerSecret == "" fallback further
				// down.
				if bearerSecret != "" && subtle.ConstantTimeCompare([]byte(token), []byte(bearerSecret)) == 1 {
					ctx := context.WithValue(r.Context(), ContextKeyIsAdmin{}, true)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				// Customer API key — validate and set in context
				if cs != nil && strings.HasPrefix(token, "gmt_") {
					if valid, _ := cs.KeyActive(token); valid {
						if !limiter.Allow(token) {
							WriteJSONError(w, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded — max 30 requests per minute", "retry after a short delay")
							return
						}
						ctx := context.WithValue(r.Context(), ContextKeyAPIKey{}, token)
						ctx = context.WithValue(ctx, ContextKeyKeyID{}, KeyID(token))
						next.ServeHTTP(w, r.WithContext(ctx))
						return
					}
				}
			}

			// Check for MPP payment credential. The HTTP-transport middleware
			// has no notion of tool/action/deliberation scope — it's a per-
			// request gate, not a per-tool one. We pass an empty expectedScope,
			// which means: any scope-bound credential (issued for a specific
			// MCP tool call) is rejected here because the credential's scope
			// won't match empty. Only an explicitly unscoped credential
			// passes, and our code path never issues those. This is by
			// design — MPP-paid MCP tool calls must go through the MCP
			// transport with proper scope binding.
			if strings.HasPrefix(auth, "Payment ") {
				credB64 := strings.TrimPrefix(auth, "Payment ")
				rcpt, err := verifyCredential(r.Context(), cfg, credB64, ChallengeScope{})
				if err != nil {
					writePaymentError(w, cfg, "https://paymentauth.org/problems/verification-failed", err.Error())
					return
				}
				rcptJSON, _ := json.Marshal(rcpt)
				w.Header().Set("Payment-Receipt", base64.RawURLEncoding.EncodeToString(rcptJSON))
				// Paying identifies no account, so the caller keeps its sandbox identity.
				next.ServeHTTP(w, r.WithContext(withSandbox(r.Context(), bearerSecret, ClientIP(r))))
				return
			}

			// No valid auth — allow sandbox mode for free tools,
			// unless RequireAuth is set (private/self-hosted posture).
			if cfg.RequireAuth {
				WriteJSONError(w, http.StatusUnauthorized, "missing_credential", "Authorization: Bearer gmt_<api_key> or Payment credential required", "add an API key, or an MPP payment credential")
				return
			}
			// Rate-limit by IP (30 req/min for sandbox) AND plumb the IP
			// into ctx so downstream handlers can run unified daily quota
			// checks against it (SandboxQuota).
			ip := ClientIP(r)
			if !limiter.Allow("sandbox:" + ip) {
				WriteJSONError(w, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded for sandbox mode", "retry after a short delay, or get an API key at /pricing")
				return
			}
			next.ServeHTTP(w, r.WithContext(withSandbox(r.Context(), bearerSecret, ip)))
		})
	}
}

// challenge is the 402 response asking the agent to pay.
type challenge struct {
	ID      string `json:"id"`
	Realm   string `json:"realm"`
	Method  string `json:"method"`
	Intent  string `json:"intent"`
	Request string `json:"request"` // base64url-encoded payment request
	Expires string `json:"expires,omitempty"`
}

type paymentRequest struct {
	Amount             string   `json:"amount"`
	Currency           string   `json:"currency"`
	Decimals           int      `json:"decimals"`
	Description        string   `json:"description"`
	PaymentMethodTypes []string `json:"paymentMethodTypes"`
	NetworkID          string   `json:"networkId,omitempty"`
	// Scope binds the credential to the specific call it was issued for.
	// The HMAC over the base64url request bytes covers everything here, so
	// any tampered scope field invalidates the challenge ID. Server-side,
	// VerifyMCPCredential checks the parsed scope against the expected
	// scope for the call — mismatch is a hard reject before settlement.
	// Without this binding, an attacker (or buggy client) could redeem a
	// credential issued for a cheap action against an expensive one.
	Scope ChallengeScope `json:"scope"`
}

// ChallengeScope pins a credential to a specific (tool, action, model,
// deliberation_id) tuple. Empty fields mean "unbound on this dimension"
// and the corresponding equality check is skipped — used when a dimension
// isn't knowable at challenge-issue time (e.g. deliberation_id for
// expert_panel, where the deliberation doesn't exist yet).
type ChallengeScope struct {
	Tool           string `json:"tool,omitempty"`
	Action         string `json:"action,omitempty"`
	Model          string `json:"model,omitempty"`
	DeliberationID string `json:"deliberation_id,omitempty"`
}

// Matches returns nil if the actual scope matches the credential's scope.
// Empty fields in `c` are unbound and skipped (the credential intentionally
// didn't pin that dimension). Returns a descriptive error on first mismatch.
func (c ChallengeScope) Matches(actual ChallengeScope) error {
	if c.Tool != "" && c.Tool != actual.Tool {
		return fmt.Errorf("scope mismatch: credential bound to tool %q, request is for %q", c.Tool, actual.Tool)
	}
	if c.Action != "" && c.Action != actual.Action {
		return fmt.Errorf("scope mismatch: credential bound to action %q, request is for %q", c.Action, actual.Action)
	}
	if c.Model != "" && c.Model != actual.Model {
		return fmt.Errorf("scope mismatch: credential bound to model %q, request is for %q", c.Model, actual.Model)
	}
	if c.DeliberationID != "" && c.DeliberationID != actual.DeliberationID {
		return fmt.Errorf("scope mismatch: credential bound to deliberation %q, request is for %q", c.DeliberationID, actual.DeliberationID)
	}
	return nil
}

type credential struct {
	Challenge challenge      `json:"challenge"`
	Source    string         `json:"source,omitempty"`
	Payload   map[string]any `json:"payload"`
}

type Receipt struct {
	Status    string `json:"status"`
	Method    string `json:"method"`
	Timestamp string `json:"timestamp"`
	Reference string `json:"reference"`
}

func writePaymentError(w http.ResponseWriter, cfg Config, errType, detail string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusPaymentRequired)
	json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
		"type":   errType,
		"title":  "Payment Verification Failed",
		"status": 402,
		"detail": detail,
	})
}

func generateChallengeID(secret, realm, method, intent, requestB64, expires string) string {
	msg := strings.Join([]string{realm, method, intent, requestB64, expires, "", ""}, "|")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// supportedMethods are the payment methods this server will accept on a
// credential. A credential claiming any other method is rejected even if
// the HMAC binds, since we have no way to settle it. Adding "tempo" here
// requires the Tempo charge settlement path to be implemented first.
var supportedMethods = map[string]bool{
	"stripe": true,
}

// usedChallenges tracks recently-redeemed challenge IDs to reject replays.
// Defense in depth — Stripe SPT one-time-use semantics also enforce this at
// settlement, but rejecting at our layer prevents wasted Stripe API calls
// and catches replays against other rails (e.g. future Tempo path) that
// might not provide token-level replay protection.
var (
	usedChallengesMu sync.Mutex
	usedChallenges   = make(map[string]time.Time)
)

// reserveChallengeID returns false if the challenge ID has been seen before
// within its expiry window. It records the ID and the expiry so we can prune
// the map as challenges age out (challenge IDs have a 5-minute TTL by default).
func reserveChallengeID(id, expires string) bool {
	if id == "" {
		return false
	}
	usedChallengesMu.Lock()
	defer usedChallengesMu.Unlock()

	// Prune expired entries opportunistically — bounds map growth without
	// a background goroutine.
	now := time.Now()
	for k, exp := range usedChallenges {
		if now.After(exp) {
			delete(usedChallenges, k)
		}
	}

	if _, seen := usedChallenges[id]; seen {
		return false
	}
	// Default expiry: 10 minutes from now (covers any reasonable challenge
	// TTL plus clock skew). Override with parsed expiry when available.
	exp := now.Add(10 * time.Minute)
	if expires != "" {
		if parsed, err := time.Parse(time.RFC3339, expires); err == nil {
			// Keep entry for an extra minute past expiry to defend against
			// clients retrying right at the boundary.
			exp = parsed.Add(1 * time.Minute)
		}
	}
	usedChallenges[id] = exp
	return true
}

// parseAndValidateCredential decodes a base64url credential, validates its
// HMAC bind, realm, expiry, method, payload, and scope against the caller's
// expected scope, and returns the parsed credential + decoded payment
// request. This is the security-critical surface — all rejection logic
// lives here. The Stripe settlement is a separate step.
//
// Scope validation MUST happen here (not after) so a scope-mismatched
// credential doesn't consume its replay-cache slot — that would let a
// client bug or buggy retry permanently lock a credential the agent paid
// for. Pass an empty ChallengeScope to skip scope checks (HTTP transport
// path that has no notion of MCP scope).
//
// Replay protection: this function reserves the challenge ID against
// reuse as the LAST step, only after every structural check (including
// scope) has passed.
func parseAndValidateCredential(cfg Config, credB64 string, expectedScope ChallengeScope) (*credential, *paymentRequest, error) {
	if cfg.HMACSecret == "" {
		return nil, nil, fmt.Errorf("server misconfigured: HMACSecret is empty")
	}

	// Decode credential
	credJSON, err := base64.RawURLEncoding.DecodeString(credB64)
	if err != nil {
		return nil, nil, fmt.Errorf("malformed credential: %w", err)
	}

	var cred credential
	if err := json.Unmarshal(credJSON, &cred); err != nil {
		return nil, nil, fmt.Errorf("invalid credential JSON: %w", err)
	}

	// Whitelist method BEFORE HMAC check — a credential claiming an unknown
	// method has no settlement path even if the HMAC could bind, so reject
	// early with a specific error.
	if !supportedMethods[cred.Challenge.Method] {
		return nil, nil, fmt.Errorf("unsupported payment method %q", cred.Challenge.Method)
	}

	// Verify challenge HMAC (stateless verification). Per spec the canonical
	// bind sequence is: realm | method | intent | request | expires | digest | opaque.
	// digest and opaque are currently always empty for our challenges.
	expectedID := generateChallengeID(
		cfg.HMACSecret,
		cred.Challenge.Realm,
		cred.Challenge.Method,
		cred.Challenge.Intent,
		cred.Challenge.Request,
		cred.Challenge.Expires,
	)

	if subtle.ConstantTimeCompare([]byte(cred.Challenge.ID), []byte(expectedID)) != 1 {
		return nil, nil, fmt.Errorf("invalid challenge ID")
	}

	// Verify realm matches — defense in depth (HMAC bind already covers
	// realm, but an attacker reusing a credential against a server with the
	// same HMAC secret across realms would slip through without this).
	if cred.Challenge.Realm != cfg.Realm {
		return nil, nil, fmt.Errorf("realm mismatch")
	}

	// Check expiry. Per spec the expires field is optional; we treat an
	// empty expires as a misconfiguration on our challenge side and reject,
	// because indefinite credentials defeat the replay-window assumption.
	if cred.Challenge.Expires == "" {
		return nil, nil, fmt.Errorf("challenge missing expires field")
	}
	expires, err := time.Parse(time.RFC3339, cred.Challenge.Expires)
	if err != nil {
		return nil, nil, fmt.Errorf("malformed expires field: %w", err)
	}
	if time.Now().After(expires) {
		return nil, nil, fmt.Errorf("challenge expired")
	}

	// Decode the embedded payment request — the HMAC binds the base64url
	// request bytes, so we can trust the decoded amount/currency/networkId.
	reqJSON, err := base64.RawURLEncoding.DecodeString(cred.Challenge.Request)
	if err != nil {
		return nil, nil, fmt.Errorf("malformed request in challenge: %w", err)
	}
	var req paymentRequest
	if err := json.Unmarshal(reqJSON, &req); err != nil {
		return nil, nil, fmt.Errorf("invalid request JSON: %w", err)
	}

	// Method-specific payload validation BEFORE replay reservation. Any
	// structural failure here is a client bug, not a redemption attempt —
	// we don't want to burn the agent's challenge ID for a malformed payload.
	switch cred.Challenge.Method {
	case "stripe":
		sptRaw, ok := cred.Payload["spt"]
		if !ok {
			return nil, nil, fmt.Errorf("missing spt in payload")
		}
		if _, ok := sptRaw.(string); !ok {
			return nil, nil, fmt.Errorf("spt must be a string")
		}
	}

	// Scope validation BEFORE replay reservation. Same rationale as the
	// payload check: a scope-mismatched credential is a client bug or an
	// attempted scope-reuse attack, not a legitimate redemption. Burning
	// the replay slot here would let the bug permanently lock a credential
	// the agent paid for.
	if err := req.Scope.Matches(expectedScope); err != nil {
		return nil, nil, err
	}

	// Replay protection: reserve the challenge ID. This is the LAST step
	// in validation — every check above is non-network and structural, so
	// reaching this point means the credential is well-formed and we're
	// about to attempt settlement. Two concurrent redemptions race here;
	// one wins, the other gets a replay rejection (saves a Stripe call).
	if !reserveChallengeID(cred.Challenge.ID, cred.Challenge.Expires) {
		return nil, nil, fmt.Errorf("credential already used (replay)")
	}

	return &cred, &req, nil
}

func verifyCredential(ctx context.Context, cfg Config, credB64 string, expectedScope ChallengeScope) (*Receipt, error) {
	cred, req, err := parseAndValidateCredential(cfg, credB64, expectedScope)
	if err != nil {
		return nil, err
	}

	// SPT presence + type already validated in parseAndValidateCredential
	// (method-specific payload check before replay reservation). Type
	// assertion here is infallible.
	spt := cred.Payload["spt"].(string)

	// Per-model amount comes from the (now scope-bound) request body, NOT
	// from cfg. The credential's scope.Model is HMAC-bound and was validated
	// against the caller's expectation above, so we trust req.Amount to be
	// the price for that model. Currency stays cfg-canonical (we only
	// support one).
	amountCents, err := strconv.ParseInt(req.Amount, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("malformed amount in credential request: %w", err)
	}

	// Create PaymentIntent with the SPT. Uses an MPP-pinned Stripe backend
	// (2026-03-04.preview API version) because stripe-go v82's default
	// (basil) doesn't natively know about shared_payment_granted_token —
	// we inject it via AddExtra, but Stripe rejects unknown fields on the
	// basil API version. The pinned backend is isolated to MPP calls; the
	// /checkout flow continues using the default basil backend.
	params := &stripe.PaymentIntentCreateParams{
		Amount:   stripe.Int64(amountCents),
		Currency: stripe.String(cfg.Currency),
		Confirm:  stripe.Bool(true),
	}
	params.AddExtra("shared_payment_granted_token", spt)

	mppClient := stripe.NewClient(stripe.Key, stripe.WithBackends(&stripe.Backends{API: getMPPBackend()}))
	pi, err := mppClient.V1PaymentIntents.Create(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("stripe payment failed: %w", err)
	}

	if pi.Status != stripe.PaymentIntentStatusSucceeded {
		return nil, fmt.Errorf("payment not succeeded: status=%s", pi.Status)
	}

	return &Receipt{
		Status:    "success",
		Method:    "stripe",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Reference: pi.ID,
	}, nil
}

// mppStripeAPIVersion is the API version required for SPT PaymentIntents
// per Stripe MPP docs. stripe-go v82.5.1 hard-codes "2025-08-27.basil" as
// its default, which doesn't accept the shared_payment_granted_token
// field. The MPP backend (below) overrides the Stripe-Version header on
// outgoing requests to this preview version.
const mppStripeAPIVersion = "2026-03-04.preview"

// stripeVersionTransport wraps an http.RoundTripper to override the
// Stripe-Version header on outgoing requests. Used to pin MPP
// PaymentIntent calls to the preview API version without affecting other
// Stripe traffic (checkout, webhooks).
type stripeVersionTransport struct {
	base    http.RoundTripper
	version string
}

func (t *stripeVersionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Clone so we don't mutate the caller's request when retries happen.
	clone := req.Clone(req.Context())
	clone.Header.Set("Stripe-Version", t.version)
	return t.base.RoundTrip(clone)
}

var (
	mppBackendOnce sync.Once
	mppBackendImpl stripe.Backend
)

// getMPPBackend returns a lazily-initialized Stripe backend pinned to the
// MPP API version. Safe for concurrent use; the sync.Once guards init.
// Subsequent calls return the same backend instance.
func getMPPBackend() stripe.Backend {
	mppBackendOnce.Do(func() {
		httpClient := &http.Client{
			Transport: &stripeVersionTransport{
				base:    http.DefaultTransport,
				version: mppStripeAPIVersion,
			},
			Timeout: 60 * time.Second,
		}
		mppBackendImpl = stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
			HTTPClient: httpClient,
		})
	})
	return mppBackendImpl
}

// ClientIP extracts the real client IP, preferring Fly-Client-IP (unforgeable).
func ClientIP(r *http.Request) string {
	if ip := r.Header.Get("Fly-Client-IP"); ip != "" {
		return strings.TrimSpace(ip)
	}
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		return strings.TrimSpace(strings.Split(fwd, ",")[0])
	}
	// Drop the port: it changes per connection, and callers key quotas and
	// sandbox identities on this value.
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
