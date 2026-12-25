package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/justinstimatze/gemot/internal/payments"
	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/webhook"
)

const testWebhookSecret = "whsec_test"

// checkoutFixture serves paid Starter sessions from a fake Stripe API. The
// session ID encodes the email typed at checkout: "cs_<n>_<email>".
type checkoutFixture struct {
	t       *testing.T
	store   *payments.CreditStore
	success http.Handler
	webhook http.Handler
}

func paidSession(id string) map[string]any {
	return map[string]any{
		"id": id, "object": "checkout.session", "payment_status": "paid",
		"customer_email": strings.SplitN(id, "_", 3)[2],
		"amount_total":   500, "metadata": map[string]string{"credits": "1000"},
	}
}

func newCheckoutFixture(t *testing.T) *checkoutFixture {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(paidSession(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]))
	}))
	t.Cleanup(api.Close)
	old := stripe.GetBackend(stripe.APIBackend)
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(api.URL)}))
	t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, old) })
	t.Setenv("STRIPE_WEBHOOK_SECRET", testWebhookSecret)

	store, err := payments.NewCreditStore(tempDB(t).RawDB())
	if err != nil {
		t.Fatal(err)
	}
	return &checkoutFixture{t: t, store: store, success: payments.SuccessHandler(store), webhook: payments.WebhookHandler(store)}
}

func (f *checkoutFixture) page(sessionID string) string {
	rec := httptest.NewRecorder()
	f.success.ServeHTTP(rec, httptest.NewRequest("GET", "/checkout/success?session_id="+sessionID, nil))
	if rec.Code != http.StatusOK {
		f.t.Errorf("success page: %d %s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func (f *checkoutFixture) deliver(sessionID string) {
	body, err := json.Marshal(map[string]any{
		"id": "evt_1", "object": "event", "type": "checkout.session.completed", "api_version": stripe.APIVersion,
		"data": map[string]any{"object": paidSession(sessionID)},
	})
	if err != nil {
		f.t.Error(err)
		return
	}
	signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: body, Secret: testWebhookSecret})
	req := httptest.NewRequest("POST", "/webhook/stripe", strings.NewReader(string(body)))
	req.Header.Set("Stripe-Signature", signed.Header)
	rec := httptest.NewRecorder()
	f.webhook.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		f.t.Errorf("webhook: %d %s", rec.Code, rec.Body)
	}
}

func (f *checkoutFixture) wantBalance(key string, want int) {
	f.t.Helper()
	if got, err := f.store.GetBalance(key); err != nil || got != want {
		f.t.Errorf("balance = %d (%v), want %d", got, err, want)
	}
}

var keyPattern = regexp.MustCompile(`gmt_[0-9a-f]+`)

func TestCheckoutNeverShowsAnExistingKey(t *testing.T) {
	for _, order := range []string{"webhook first", "page first"} {
		t.Run(order, func(t *testing.T) {
			f := newCheckoutFixture(t)
			key, err := f.store.GenerateKey("owner@example.com", "", "", 100)
			if err != nil {
				t.Fatal(err)
			}
			const sess = "cs_1_owner@example.com"
			if order == "webhook first" {
				f.deliver(sess)
			}
			for i := range 2 {
				if page := f.page(sess); keyPattern.MatchString(page) || strings.Contains(page, key[4:12]) {
					t.Errorf("page load %d shows a key this session did not create", i+1)
				}
			}
			f.deliver(sess)
			f.deliver(sess)
			f.wantBalance(key, 1100)
			if page := f.page(sess); keyPattern.MatchString(page) {
				t.Error("page shows the existing key once the credits are applied")
			}
		})
	}
}

func TestCheckoutShowsTheKeyItCreated(t *testing.T) {
	for _, order := range []string{"webhook first", "page first"} {
		t.Run(order, func(t *testing.T) {
			f := newCheckoutFixture(t)
			const first, second = "cs_1_new@example.com", "cs_2_new@example.com"
			if order == "webhook first" {
				f.deliver(first)
			}
			key := keyPattern.FindString(f.page(first))
			if key == "" {
				t.Fatal("buyer was not shown the new key")
			}
			f.deliver(first)
			f.wantBalance(key, 1000)

			// A later top-up lands on the same key, stays hidden, and does not
			// make the first session look unprocessed when Stripe resends it.
			f.deliver(second)
			f.deliver(first)
			f.wantBalance(key, 2000)
			if strings.Contains(f.page(second), key) {
				t.Error("the top-up session shows the existing key")
			}
			if got := keyPattern.FindString(f.page(first)); got != key {
				t.Errorf("reloading the first page shows %q, want the key it created", got)
			}
			f.wantBalance(key, 2000)
		})
	}
}

func TestCheckoutPageAndWebhookRace(t *testing.T) {
	f := newCheckoutFixture(t)
	for i := range 5 {
		sess := fmt.Sprintf("cs_%d_race%d@example.com", i, i)
		var wg sync.WaitGroup
		pages := make([]string, 3)
		for j := range pages {
			wg.Add(2)
			go func() { defer wg.Done(); pages[j] = f.page(sess) }()
			go func() { defer wg.Done(); f.deliver(sess) }()
		}
		wg.Wait()
		key := keyPattern.FindString(pages[0])
		if key == "" {
			t.Fatal("no key shown")
		}
		for _, p := range pages {
			if got := keyPattern.FindString(p); got != key {
				t.Errorf("pages show different keys: %q and %q", got, key)
			}
		}
		f.wantBalance(key, 1000)
	}
}
