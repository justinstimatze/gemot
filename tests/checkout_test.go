package tests

import (
	"database/sql"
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

// buyerEmail is what every buyer types at checkout.
const buyerEmail = "buyer@example.com"

// checkoutFixture runs the checkout handlers against a fake Stripe API, which
// keeps the metadata of each session it creates.
type checkoutFixture struct {
	t        *testing.T
	db       *sql.DB
	store    *payments.CreditStore
	sessions map[string]map[string]string
	checkout http.Handler
	success  http.Handler
	webhook  http.Handler
}

func (f *checkoutFixture) paidSession(id string) map[string]any {
	return map[string]any{
		"id": id, "object": "checkout.session", "payment_status": "paid", "url": "https://stripe.test/" + id,
		"customer_details": map[string]string{"email": buyerEmail},
		"amount_total":     500, "metadata": f.sessions[id],
	}
}

func newCheckoutFixture(t *testing.T) *checkoutFixture {
	t.Helper()
	f := &checkoutFixture{t: t, db: tempDB(t).RawDB(), sessions: map[string]map[string]string{}}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if r.Method == "POST" {
			id = fmt.Sprintf("cs_%d", len(f.sessions)+1)
			f.sessions[id] = map[string]string{}
			_ = r.ParseForm()
			for name, values := range r.PostForm {
				if field, ok := strings.CutPrefix(name, "metadata["); ok {
					f.sessions[id][strings.TrimSuffix(field, "]")] = values[0]
				}
			}
		}
		_ = json.NewEncoder(w).Encode(f.paidSession(id))
	}))
	t.Cleanup(api.Close)
	old := stripe.GetBackend(stripe.APIBackend)
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(api.URL)}))
	t.Cleanup(func() { stripe.SetBackend(stripe.APIBackend, old) })
	t.Setenv("STRIPE_WEBHOOK_SECRET", testWebhookSecret)

	store, err := payments.NewCreditStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	f.store = store
	f.checkout = payments.CheckoutHandler(store, "https://gemot.test")
	f.success = payments.SuccessHandler(store)
	f.webhook = payments.WebhookHandler(store)
	return f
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
	if code := f.deliverCode(sessionID); code != http.StatusOK {
		f.t.Errorf("webhook: %d", code)
	}
}

func (f *checkoutFixture) deliverCode(sessionID string) int {
	body, err := json.Marshal(map[string]any{
		"id": "evt_1", "object": "event", "type": "checkout.session.completed", "api_version": stripe.APIVersion,
		"data": map[string]any{"object": f.paidSession(sessionID)},
	})
	if err != nil {
		f.t.Error(err)
		return 0
	}
	signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: body, Secret: testWebhookSecret})
	req := httptest.NewRequest("POST", "/webhook/stripe", strings.NewReader(string(body)))
	req.Header.Set("Stripe-Signature", signed.Header)
	rec := httptest.NewRecorder()
	f.webhook.ServeHTTP(rec, req)
	return rec.Code
}

func (f *checkoutFixture) wantBalance(key string, want int) {
	f.t.Helper()
	if got, err := f.store.GetBalance(key); err != nil || got != want {
		f.t.Errorf("balance = %d (%v), want %d", got, err, want)
	}
}

var keyPattern = regexp.MustCompile(`gmt_[0-9a-f]+`)

// open starts a purchase and returns the ID of the session it created. Every
// session is paid as soon as it exists.
func (f *checkoutFixture) open(req *http.Request) string {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.checkout.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		f.t.Fatalf("checkout: %d %s", rec.Code, rec.Body)
	}
	return rec.Header().Get("Location")[len("https://stripe.test/"):]
}

func formPost(body string) *http.Request {
	req := httptest.NewRequest("POST", "/checkout", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

func (f *checkoutFixture) existingKey(email string) string {
	f.t.Helper()
	key, err := f.store.GenerateKey(email, "", "", 100)
	if err != nil {
		f.t.Fatal(err)
	}
	return key
}

func (f *checkoutFixture) keyCount() (n int) {
	f.t.Helper()
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM api_keys`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestCheckoutWithAKeyAddsCreditsToIt(t *testing.T) {
	for _, order := range []string{"webhook first", "page first"} {
		for _, how := range []string{"header", "form"} {
			t.Run(order+", "+how, func(t *testing.T) {
				f := newCheckoutFixture(t)
				key := f.existingKey("one@example.com")
				newer := f.existingKey(buyerEmail) // the email typed at checkout has a key of its own
				req := formPost("pack=Starter&api_key=" + key)
				if how == "header" {
					req = httptest.NewRequest("GET", "/checkout?pack=Starter", nil)
					req.Header.Set("Authorization", "Bearer "+key)
				}
				sess := f.open(req)
				for name, value := range f.sessions[sess] {
					if strings.Contains(value, key) {
						t.Errorf("Stripe was sent the key itself, in %s", name)
					}
				}
				if order == "webhook first" {
					f.deliver(sess)
				}
				for range 2 {
					if page := f.page(sess); keyPattern.MatchString(page) || !strings.Contains(page, "added to your existing key") {
						t.Errorf("top-up page: %s", page)
					}
					f.deliver(sess)
				}
				f.wantBalance(key, 1100)
				f.wantBalance(newer, 100)
				if n := f.keyCount(); n != 2 {
					t.Errorf("%d keys exist, want the 2 from before", n)
				}
			})
		}
	}
}

func TestCheckoutWithoutAKeyCreatesOneAndShowsItOnce(t *testing.T) {
	for _, order := range []string{"webhook first", "page first"} {
		t.Run(order, func(t *testing.T) {
			f := newCheckoutFixture(t)
			existing := f.existingKey(buyerEmail)
			sess := f.open(httptest.NewRequest("GET", "/checkout?pack=Starter&email="+buyerEmail, nil))
			if order == "webhook first" {
				f.deliver(sess)
			}
			key := keyPattern.FindString(f.page(sess))
			if key == "" || key == existing {
				t.Fatalf("buyer was shown %q, want a new key", key)
			}
			if page := f.page(sess); keyPattern.MatchString(page) || !strings.Contains(page, "already shown") {
				t.Errorf("second page load: %s", page)
			}
			f.deliver(sess)
			f.deliver(sess)
			f.wantBalance(key, 1000)
			f.wantBalance(existing, 100)
		})
	}
}

func TestCheckoutRefusesABadKey(t *testing.T) {
	f := newCheckoutFixture(t)
	key, suspended := f.existingKey("a@example.com"), f.existingKey("b@example.com")
	if _, err := f.db.Exec(`UPDATE api_keys SET suspended = 1 WHERE key = $1`, suspended); err != nil {
		t.Fatal(err)
	}
	header := func(v string) *http.Request {
		req := httptest.NewRequest("GET", "/checkout?pack=Starter", nil)
		req.Header.Set("Authorization", v)
		return req
	}
	jsonBody := httptest.NewRequest("POST", "/checkout?pack=Starter", strings.NewReader(`{"api_key":"`+key+`"}`))
	jsonBody.Header.Set("Content-Type", "application/json")
	for name, tc := range map[string]struct {
		req  *http.Request
		want int
	}{
		"unknown":          {formPost("pack=Starter&api_key=gmt_unknown"), 401},
		"suspended":        {formPost("pack=Starter&api_key=" + suspended), 401},
		"empty field":      {formPost("pack=Starter&api_key="), 401},
		"no field":         {formPost("pack=Starter"), 401},
		"unreadable body":  {jsonBody, 401},
		"unknown header":   {header("Bearer gmt_unknown"), 401},
		"malformed header": {header(key), 401},
		"in the URL":       {httptest.NewRequest("GET", "/checkout?pack=Starter&api_key="+key, nil), 400},
	} {
		rec := httptest.NewRecorder()
		f.checkout.ServeHTTP(rec, tc.req)
		if rec.Code != tc.want || len(f.sessions) != 0 {
			t.Errorf("%s: status %d with %d sessions opened, want %d and none", name, rec.Code, len(f.sessions), tc.want)
		}
	}
}

// Sessions opened by an older version say nothing about a key. The webhook
// gives them a new one; the page only reports, because the older version may
// have applied the session without a record of it.
func TestCheckoutSessionFromAnOlderVersion(t *testing.T) {
	f := newCheckoutFixture(t)
	existing := f.existingKey(buyerEmail)
	const sess = "cs_old"
	f.sessions[sess] = map[string]string{"credits": "1000", "pack": "Starter", "email": buyerEmail}
	if page := f.page(sess); keyPattern.MatchString(page) || f.keyCount() != 1 {
		t.Errorf("the page applied the session: %s", page)
	}
	f.deliver(sess)
	key := keyPattern.FindString(f.page(sess))
	if key == "" || key == existing {
		t.Fatalf("buyer was shown %q, want a new key", key)
	}
	f.deliver(sess)
	f.wantBalance(key, 1000)
	f.wantBalance(existing, 100)
}

func TestCheckoutForADeletedKeyIsRetried(t *testing.T) {
	f := newCheckoutFixture(t)
	key := f.existingKey(buyerEmail)
	sess := f.open(formPost("pack=Starter&api_key=" + key))
	if _, err := f.db.Exec(`DELETE FROM api_keys`); err != nil {
		t.Fatal(err)
	}
	if code := f.deliverCode(sess); code != http.StatusInternalServerError {
		t.Errorf("webhook answered %d, want 500 so that Stripe retries", code)
	}
	if page := f.page(sess); keyPattern.MatchString(page) || f.keyCount() != 0 {
		t.Errorf("credits for a missing key went elsewhere: %s", page)
	}
}

func TestCheckoutPageAndWebhookRace(t *testing.T) {
	f := newCheckoutFixture(t)
	for range 5 {
		sess := f.open(httptest.NewRequest("GET", "/checkout?pack=Starter", nil))
		var wg sync.WaitGroup
		pages := make([]string, 3)
		for j := range pages {
			wg.Add(2)
			go func() { defer wg.Done(); pages[j] = f.page(sess) }()
			go func() { defer wg.Done(); f.deliver(sess) }()
		}
		wg.Wait()
		var shown []string
		for _, p := range pages {
			if key := keyPattern.FindString(p); key != "" {
				shown = append(shown, key)
			}
		}
		if len(shown) != 1 {
			t.Fatalf("%d pages show a key, want exactly 1", len(shown))
		}
		f.wantBalance(shown[0], 1000)
	}
	if n := f.keyCount(); n != 5 {
		t.Errorf("5 purchases made %d keys", n)
	}
}
