package payments

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/checkout/session"
	"github.com/stripe/stripe-go/v82/webhook"
)

// checkout-key.html shows a buyer their new key. It is executed with a
// CheckoutResult.
//
//go:embed checkout-key.html
var keyPageHTML string

var keyPage = template.Must(template.New("key").Parse(keyPageHTML))

// checkoutMessage fills messagePage. Help, if set, ends in the support address.
type checkoutMessage struct{ Title, Text, Help string }

var messagePage = template.Must(template.New("message").Parse(`<!DOCTYPE html><html><head><title>Gemot — {{.Title}}</title>
<meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<link href="https://fonts.googleapis.com/css2?family=Inter:wght@400;500;600;700&display=swap" rel="stylesheet">
</head>
<body style="font-family:'Inter',system-ui,sans-serif;max-width:600px;margin:4rem auto;padding:1.5rem;background:#fafaf8;color:#0f172a;">
<h1 style="font-size:1.5rem;font-weight:700;margin-bottom:1rem;">{{.Title}}</h1>
<p style="color:#64748b;margin-bottom:1rem;">{{.Text}}{{if .Help}} {{.Help}} <a href="mailto:justin@gemot.dev" style="color:#4f46e5;">justin@gemot.dev</a>.{{end}}</p>
<p><a href="https://gemot.dev" style="color:#4f46e5;">Return to gemot.dev</a></p>
</body></html>`))

// CreditPack defines a purchasable credit pack.
type CreditPack struct {
	Name     string
	Credits  int
	PriceUSD int64 // in cents
}

var CreditPacks = []CreditPack{
	{Name: "Starter", Credits: PackStarter, PriceUSD: 500},
	{Name: "Standard", Credits: PackStandard, PriceUSD: 2000},
	{Name: "Pro", Credits: PackPro, PriceUSD: 5000},
	// Micro: a sub-dollar top-up ($0.10 → 100000 USDC atomic units) for agents
	// paying over the x402/USDC rail. It sits below Stripe's 50c SPT floor, so
	// CheckoutHandler rejects it for card checkout — it is x402/buy_credits only.
	{Name: "Micro", Credits: 10, PriceUSD: 10},
}

// Session metadata says where the credits go. Sessions opened by a version that
// set neither key are applied by the webhook alone (see SuccessHandler).
const (
	metaKeyRef = "key_ref" // add credits to the key with this KeyID
	metaNewKey = "new_key" // create a key
)

// CheckoutHandler creates a Stripe Checkout session for purchasing credits.
// GET /checkout?pack=starter|standard|pro buys a new key. With a key in the
// Authorization header, or in the api_key field of a POST form, the purchase
// adds credits to that key. A key in the URL is refused: URLs end up in logs.
func CheckoutHandler(store *CreditStore, baseURL string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		packName := r.FormValue("pack")
		email := r.FormValue("email") // optional receipt address; Stripe Checkout asks for it if empty

		if r.URL.Query().Has("api_key") {
			WriteJSONError(w, http.StatusBadRequest, "api_key_in_url", "do not put an API key in a URL", "send it in the Authorization header or in a POST form body")
			return
		}
		key := BearerToken(r.Header.Get("Authorization"))
		if key == "" {
			key = strings.TrimSpace(r.PostFormValue("api_key"))
		}
		// Only a plain GET buys a new key. A POST or a header whose key is
		// missing or unreadable is a failed top-up, not a request for a new key.
		if r.Method == http.MethodPost || r.Header.Get("Authorization") != "" {
			active, err := store.KeyActive(key)
			if err != nil {
				slog.Error("checkout: key lookup failed", "error", err)
				WriteJSONError(w, http.StatusInternalServerError, "key_lookup_failed", "could not check the API key", "retry in a moment")
				return
			}
			if !active {
				WriteJSONError(w, http.StatusUnauthorized, "invalid_api_key", "invalid API key — nothing was charged", "go back and check the key, or buy without one to get a new key")
				return
			}
		}

		var pack *CreditPack
		for i := range CreditPacks {
			if CreditPacks[i].Name == packName || (packName == "" && i == 0) {
				pack = &CreditPacks[i]
				break
			}
		}
		// Case-insensitive fallback
		if pack == nil {
			for i := range CreditPacks {
				if strings.EqualFold(packName, CreditPacks[i].Name) {
					pack = &CreditPacks[i]
					break
				}
			}
		}
		if pack == nil {
			WriteJSONError(w, http.StatusBadRequest, "invalid_pack", "invalid pack — use Starter, Standard, or Pro", "see /pricing for available packs")
			return
		}
		// Sub-floor packs (below Stripe's card minimum) are x402/USDC-only: they
		// exist for buy_credits over the ATXP rail, and Stripe would reject a
		// session below its 50c minimum anyway.
		if pack.PriceUSD < MPPSPTMinimumCents {
			WriteJSONError(w, http.StatusBadRequest, "pack_requires_x402", "this pack is available only via buy_credits (x402/USDC), not card checkout", "call the account tool's buy_credits action instead")
			return
		}

		params := &stripe.CheckoutSessionParams{
			Mode: stripe.String(string(stripe.CheckoutSessionModePayment)),
			LineItems: []*stripe.CheckoutSessionLineItemParams{
				{
					PriceData: &stripe.CheckoutSessionLineItemPriceDataParams{
						Currency:   stripe.String("usd"),
						UnitAmount: stripe.Int64(pack.PriceUSD),
						ProductData: &stripe.CheckoutSessionLineItemPriceDataProductDataParams{
							Name:        stripe.String(fmt.Sprintf("Gemot %s — %d credits", pack.Name, pack.Credits)),
							Description: stripe.String(fmt.Sprintf("%d credits for Gemot deliberation analysis", pack.Credits)),
						},
					},
					Quantity: stripe.Int64(1),
				},
			},
			SuccessURL: stripe.String(baseURL + "/checkout/success?session_id={CHECKOUT_SESSION_ID}"),
			CancelURL:  stripe.String(baseURL + "/checkout/cancel"),
			ConsentCollection: &stripe.CheckoutSessionConsentCollectionParams{
				TermsOfService: stripe.String("required"),
			},
			CustomText: &stripe.CheckoutSessionCustomTextParams{
				TermsOfServiceAcceptance: &stripe.CheckoutSessionCustomTextTermsOfServiceAcceptanceParams{
					Message: stripe.String("I agree to the [Terms of Service](https://gemot.dev/terms) and [Privacy Policy](https://gemot.dev/privacy)"),
				},
			},
		}
		// Let Stripe Checkout collect the email; only pre-fill if provided
		if email != "" {
			params.CustomerEmail = stripe.String(email)
		}
		params.AddMetadata("credits", fmt.Sprintf("%d", pack.Credits))
		params.AddMetadata("pack", pack.Name)
		if key != "" {
			params.AddMetadata(metaKeyRef, KeyID(key))
		} else {
			params.AddMetadata(metaNewKey, "1")
		}

		s, err := session.New(params)
		if err != nil {
			slog.Error("stripe checkout error", "error", err)
			WriteJSONError(w, http.StatusInternalServerError, "checkout_session_failed", "failed to create checkout session", "retry, or report at https://gemot.dev/contact")
			return
		}

		// nosemgrep: go.lang.security.injection.open-redirect.open-redirect -- s.URL is the Stripe-issued Checkout Session URL from the Stripe API, not user input
		http.Redirect(w, r, s.URL, http.StatusSeeOther)
	}
}

// WebhookHandler processes Stripe webhook events.
// POST /webhook/stripe
func WebhookHandler(store *CreditStore) http.HandlerFunc {
	webhookSecret := os.Getenv("STRIPE_WEBHOOK_SECRET")

	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 65536))
		if err != nil {
			WriteJSONError(w, http.StatusBadRequest, "read_error", "could not read request body", "")
			return
		}

		var event stripe.Event

		if webhookSecret == "" {
			slog.Error("webhook: STRIPE_WEBHOOK_SECRET not set, rejecting event")
			WriteJSONError(w, http.StatusServiceUnavailable, "webhook_not_configured", "webhook not configured", "")
			return
		}
		event, err = webhook.ConstructEvent(body, r.Header.Get("Stripe-Signature"), webhookSecret)
		if err != nil {
			slog.Error("webhook signature verification failed", "error", err)
			WriteJSONError(w, http.StatusBadRequest, "invalid_signature", "invalid signature", "")
			return
		}

		if event.Type == "checkout.session.completed" {
			var sess stripe.CheckoutSession
			if err := json.Unmarshal(event.Data.Raw, &sess); err != nil {
				slog.Error("webhook parse error", "error", err)
				WriteJSONError(w, http.StatusBadRequest, "parse_error", "could not parse event payload", "")
				return
			}

			email := sess.CustomerEmail
			if email == "" && sess.CustomerDetails != nil {
				email = sess.CustomerDetails.Email
			}
			credits := 0
			if c, ok := sess.Metadata["credits"]; ok {
				_, _ = fmt.Sscanf(c, "%d", &credits)
			}
			customerID := ""
			if sess.Customer != nil {
				customerID = sess.Customer.ID
			}

			// Verify payment amount matches claimed credits
			expectedAmount := int64(0)
			for _, p := range CreditPacks {
				if fmt.Sprintf("%d", p.Credits) == sess.Metadata["credits"] {
					expectedAmount = p.PriceUSD
					break
				}
			}
			if expectedAmount > 0 && sess.AmountTotal != expectedAmount {
				slog.Warn("webhook: amount mismatch", "session_id", sess.ID, "got", sess.AmountTotal, "expected", expectedAmount)
				w.WriteHeader(http.StatusOK) // ACK to Stripe but don't provision
				return
			}

			if credits > 0 {
				res, err := store.ProvisionCheckout(sess.ID, sess.Metadata[metaKeyRef], email, customerID, credits)
				if err != nil {
					slog.Error("webhook: failed to provision checkout", "session_id", sess.ID, "error", err)
					w.WriteHeader(http.StatusInternalServerError) // Stripe retries
					return
				}
				slog.Info("webhook: checkout provisioned", "session_id", sess.ID, "key_id", KeyID(res.Key), "applied", res.Applied, "created_key", res.Created, "credits", credits, "balance", res.Balance)
			}
		}

		w.WriteHeader(http.StatusOK)
	}
}

// SuccessHandler shows the API key a purchase created, once. A purchase that
// added credits to an existing key says so and shows nothing of that key.
// It applies the purchase itself if the webhook hasn't arrived yet, except for
// sessions that do not say where the credits go: those were opened by an older
// version, which may have applied them already without leaving a record here.
// GET /checkout/success?session_id=cs_...
func SuccessHandler(store *CreditStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.URL.Query().Get("session_id")
		if sessionID == "" {
			WriteJSONError(w, http.StatusBadRequest, "missing_session_id", "missing session_id", "pass ?session_id=<stripe_checkout_session_id>")
			return
		}

		// Look up the session to get the email and payment status
		slog.Info("success page accessed", "session_prefix", sessionID[:min(len(sessionID), 20)]+"...", "remote_addr", r.RemoteAddr)
		s, err := session.Get(sessionID, nil)
		if err != nil {
			slog.Warn("success page: invalid session", "session_prefix", sessionID[:min(len(sessionID), 20)]+"...", "remote_addr", r.RemoteAddr)
			WriteJSONError(w, http.StatusBadRequest, "invalid_session", "invalid session", "")
			return
		}

		email := s.CustomerEmail
		if email == "" && s.CustomerDetails != nil {
			email = s.CustomerDetails.Email
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		show := func(page *template.Template, data any) {
			if err := page.Execute(w, data); err != nil {
				slog.Error("success page: render failed", "session_id", s.ID, "error", err)
			}
		}

		// If session is not paid yet, show processing message
		if s.PaymentStatus != stripe.CheckoutSessionPaymentStatusPaid {
			show(messagePage, checkoutMessage{Title: "Payment processing...", Text: "Your payment is still being processed. Please refresh this page in a few seconds."})
			return
		}

		credits := 0
		if c, ok := s.Metadata["credits"]; ok {
			_, _ = fmt.Sscanf(c, "%d", &credits)
		}
		customerID := ""
		if s.Customer != nil {
			customerID = s.Customer.ID
		}
		keyRef := s.Metadata[metaKeyRef]
		var res CheckoutResult
		if keyRef != "" || s.Metadata[metaNewKey] != "" {
			res, err = store.ProvisionCheckout(s.ID, keyRef, email, customerID, credits)
		} else {
			res, err = store.CheckoutOutcome(s.ID)
		}
		if err != nil {
			if !errors.Is(err, ErrCheckoutPending) {
				slog.Error("success page: failed to provision checkout", "session_id", s.ID, "error", err)
			}
			show(messagePage, checkoutMessage{Title: "Payment received!", Text: "Your credits are being added. Refresh this page in a minute.", Help: "If this message stays, email"})
			return
		}
		if !res.Created {
			show(messagePage, checkoutMessage{Title: "Payment received!", Text: fmt.Sprintf("%d credits were added to your existing key. Its balance is now %d credits.", credits, res.Balance), Help: "Questions? Email"})
			return
		}
		first, err := store.ClaimKeyDisplay(s.ID)
		if err != nil {
			slog.Error("success page: failed to claim key display", "session_id", s.ID, "error", err)
			show(messagePage, checkoutMessage{Title: "Payment received!", Text: "Your key is ready but could not be shown. Refresh this page in a minute.", Help: "If this message stays, email"})
			return
		}
		if !first {
			show(messagePage, checkoutMessage{Title: "Key already shown", Text: "This purchase created an API key, which was shown once when this page first opened.", Help: "If you did not save it, email"})
			return
		}
		show(keyPage, res)
	}
}

// CancelHandler shows cancellation page.
func CancelHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = messagePage.Execute(w, checkoutMessage{Title: "Purchase cancelled", Text: "No charges were made."})
	}
}
