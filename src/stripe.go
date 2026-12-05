package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// payments answers the model's Stripe requests (Payments.Stripe) on the
// Stripe API: an account's test mode (a secret key sk_test_…) or
// stripe-mock. A card the card form made is attached to the rider's
// customer; a ride's fare is held by a payment intent with a manual
// capture, captured when the ride is completed, cancelled when it is;
// a refund gives an amount back. Stripe's card errors are the model's
// declines; a fault of Stripe or the network leaves the request to the
// model's timeout.
type payments struct {
	url    string // https://api.stripe.com, or stripe-mock
	key    string // the secret key
	client *http.Client
	// mock: the API is stripe-mock, which checks the requests against
	// Stripe's specification but answers fixed objects: a 200 is the
	// outcome asked for (a hold whatever the fixture's status).
	mock bool
}

// stripeError is an error Stripe answered: its type (card_error,
// invalid_request_error, …) and the message for people.
type stripeError struct {
	Status  int
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *stripeError) Error() string {
	return fmt.Sprintf("stripe: %d %s %s: %s", e.Status, e.Type, e.Code, e.Message)
}

// declined reports whether Stripe refused the request for a reason the
// rider or the office should see (a card error or an invalid request),
// not for a fault of its own.
func declined(err error) (*stripeError, bool) {
	var se *stripeError
	if errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Status != http.StatusTooManyRequests {
		return se, true
	}
	return nil, false
}

// post calls the Stripe API with a form: idem is the Idempotency-Key, so a
// repeated engine request makes no second charge.
func (p *payments) post(ctx context.Context, path string, form url.Values, idem string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.url, "/")+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.SetBasicAuth(p.key, "")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Stripe-Version", "2024-06-20")
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct{ Error stripeError }
		_ = json.Unmarshal(body, &e)
		e.Error.Status = resp.StatusCode
		if e.Error.Message == "" {
			e.Error.Message = http.StatusText(resp.StatusCode)
		}
		return &e.Error
	}
	return json.Unmarshal(body, out)
}

// The requests of Payments.Stripe, as reasonrd openapi --integrations
// gives them.
type attachCardReq struct {
	CardID        string `json:"cardId"`
	Customer      string `json:"customer"`
	RiderID       string `json:"riderId"`
	DriverID      string `json:"driverId"`
	PaymentMethod string `json:"paymentMethod"`
}

type chargeReq struct {
	TopUpID       string `json:"topUpId"`
	Customer      string `json:"customer"`
	PaymentMethod string `json:"paymentMethod"`
	Cents         int64  `json:"cents"`
}

type authorizeReq struct {
	PaymentID     string `json:"paymentId"`
	Customer      string `json:"customer"`
	PaymentMethod string `json:"paymentMethod"`
	Cents         int64  `json:"cents"`
}

type intentReq struct {
	PaymentID string `json:"paymentId"`
	Intent    string `json:"intent"`
	Cents     int64  `json:"cents"`
}

// attachCard saves a card: the rider's or the driver's customer (created
// on the first card) gets the payment method; the answer tells the card's brand, last
// digits and expiry, or Stripe's decline.
func (p *payments) attachCard(ctx context.Context, body []byte) (*Reply, error) {
	var r attachCardReq
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	in := requestOf(ctx)
	path := "/api/Payments.Card/" + r.CardID
	customer := r.Customer
	if customer == "" {
		var c struct{ ID string }
		form := url.Values{"metadata[tenant]": {in.tenant}}
		if r.RiderID != "" {
			form.Set("metadata[rider]", r.RiderID)
		}
		if r.DriverID != "" {
			form.Set("metadata[driver]", r.DriverID)
		}
		if err := p.post(ctx, "/v1/customers", form, in.key+":customer", &c); err != nil {
			if se, ok := declined(err); ok {
				return &Reply{Path: path + "/CardDeclined", Args: map[string]string{"declineReason": se.Message}}, nil
			}
			return nil, err
		}
		customer = c.ID
	}
	var pm struct {
		Card struct {
			Brand    string `json:"brand"`
			Last4    string `json:"last4"`
			ExpMonth int    `json:"exp_month"`
			ExpYear  int    `json:"exp_year"`
		} `json:"card"`
	}
	if err := p.post(ctx, "/v1/payment_methods/"+url.PathEscape(r.PaymentMethod)+"/attach",
		url.Values{"customer": {customer}}, in.key+":attach", &pm); err != nil {
		if se, ok := declined(err); ok {
			return &Reply{Path: path + "/CardDeclined", Args: map[string]string{"declineReason": se.Message}}, nil
		}
		return nil, err
	}
	return &Reply{Path: path + "/CardAttached", Args: map[string]any{
		"customer": customer, "cardBrand": pm.Card.Brand, "cardLast4": pm.Card.Last4,
		"expMonth": pm.Card.ExpMonth, "expYear": pm.Card.ExpYear,
	}}, nil
}

// authorize holds a ride's fare: a payment intent confirmed off session
// with a manual capture. requires_capture is the hold; a card error, an
// authentication Stripe would ask the rider for or any other status is a
// decline.
func (p *payments) authorize(ctx context.Context, body []byte) (*Reply, error) {
	var r authorizeReq
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	in := requestOf(ctx)
	path := "/api/Payments.Payment/" + r.PaymentID
	form := url.Values{
		"amount": {strconv.FormatInt(r.Cents, 10)}, "currency": {"usd"},
		"customer": {r.Customer}, "payment_method": {r.PaymentMethod},
		"capture_method": {"manual"}, "confirm": {"true"}, "off_session": {"true"},
		"metadata[payment]": {r.PaymentID}, "metadata[tenant]": {in.tenant},
	}
	var pi struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := p.post(ctx, "/v1/payment_intents", form, in.key, &pi); err != nil {
		if se, ok := declined(err); ok {
			return &Reply{Path: path + "/Declined", Args: map[string]string{"declineReason": se.Message}}, nil
		}
		return nil, err
	}
	if pi.Status != "requires_capture" && !p.mock {
		return &Reply{Path: path + "/Declined", Args: map[string]string{"declineReason": "The card was not authorized: " + pi.Status}}, nil
	}
	return &Reply{Path: path + "/Authorized", Args: map[string]string{"paymentIntent": pi.ID}}, nil
}

// charge tops a driver's balance up: a payment intent confirmed off
// session and captured at once. succeeded is the charge; a card error,
// an authentication Stripe would ask the driver for or any other status
// is a decline.
func (p *payments) charge(ctx context.Context, body []byte) (*Reply, error) {
	var r chargeReq
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	in := requestOf(ctx)
	path := "/api/Payments.TopUp/" + r.TopUpID
	form := url.Values{
		"amount": {strconv.FormatInt(r.Cents, 10)}, "currency": {"usd"},
		"customer": {r.Customer}, "payment_method": {r.PaymentMethod},
		"confirm": {"true"}, "off_session": {"true"},
		"metadata[topUp]": {r.TopUpID}, "metadata[tenant]": {in.tenant},
	}
	var pi struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := p.post(ctx, "/v1/payment_intents", form, in.key, &pi); err != nil {
		if se, ok := declined(err); ok {
			return &Reply{Path: path + "/ChargeDeclined", Args: map[string]string{"declineReason": se.Message}}, nil
		}
		return nil, err
	}
	if pi.Status != "succeeded" && !p.mock {
		return &Reply{Path: path + "/ChargeDeclined", Args: map[string]string{"declineReason": "The card was not charged: " + pi.Status}}, nil
	}
	return &Reply{Path: path + "/Charged", Args: map[string]string{"paymentIntent": pi.ID}}, nil
}

// capture takes the fare held: up to the amount authorized.
func (p *payments) capture(ctx context.Context, body []byte) (*Reply, error) {
	var r intentReq
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	path := "/api/Payments.Payment/" + r.PaymentID
	var pi struct {
		Status         string `json:"status"`
		AmountReceived int64  `json:"amount_received"`
	}
	if err := p.post(ctx, "/v1/payment_intents/"+url.PathEscape(r.Intent)+"/capture",
		url.Values{"amount_to_capture": {strconv.FormatInt(r.Cents, 10)}}, requestOf(ctx).key, &pi); err != nil {
		if se, ok := declined(err); ok {
			return &Reply{Path: path + "/CaptureFailed", Args: map[string]string{"failReason": se.Message}}, nil
		}
		return nil, err
	}
	got := pi.AmountReceived
	if got == 0 {
		got = r.Cents // stripe-mock answers a fixed intent
	}
	return &Reply{Path: path + "/Captured", Args: map[string]string{"capturedAmount": dollars(got)}}, nil
}

// cancel releases a hold; the model needs no answer.
func (p *payments) cancel(ctx context.Context, body []byte) (*Reply, error) {
	var r intentReq
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	var pi struct{ Status string }
	if err := p.post(ctx, "/v1/payment_intents/"+url.PathEscape(r.Intent)+"/cancel", url.Values{}, requestOf(ctx).key, &pi); err != nil {
		if _, ok := declined(err); ok {
			return nil, nil // already captured or cancelled: nothing is held
		}
		return nil, err
	}
	return nil, nil
}

// refund gives an amount of a captured payment back.
func (p *payments) refund(ctx context.Context, body []byte) (*Reply, error) {
	var r intentReq
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	var re struct {
		Amount int64  `json:"amount"`
		Status string `json:"status"`
	}
	if err := p.post(ctx, "/v1/refunds", url.Values{"payment_intent": {r.Intent}, "amount": {strconv.FormatInt(r.Cents, 10)}},
		requestOf(ctx).key, &re); err != nil {
		return nil, err
	}
	got := re.Amount
	if got == 0 {
		got = r.Cents
	}
	return &Reply{Path: "/api/Payments.Payment/" + r.PaymentID + "/Refunded", Args: map[string]string{"refundedAmount": dollars(got)}}, nil
}

// dollars is an amount in cents as the model's decimal.
func dollars(cents int64) string {
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

// webhook takes Stripe's events (POST /stripe/webhook) signed with the
// endpoint's secret: a hold Stripe releases by itself (an authorization
// expires after seven days) is the payment's decline when it was still
// held, its failed capture when it was being captured. Other events are
// acknowledged; the requests' answers already told the model.
func (s *Service) webhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := verifyStripe(r.Header.Get("Stripe-Signature"), body, s.WebhookSecret, time.Now()); err != nil {
		s.Log.Warn("a Stripe event is rejected", "err", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var ev struct {
		Type string `json:"type"`
		Data struct {
			Object struct {
				ID       string            `json:"id"`
				Metadata map[string]string `json:"metadata"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	md := ev.Data.Object.Metadata
	if ev.Type != "payment_intent.canceled" || md["payment"] == "" || md["tenant"] == "" {
		return
	}
	reply := &Reply{Path: "/api/Payments.Payment/" + md["payment"] + "/Declined",
		Args: map[string]string{"declineReason": "Stripe released the hold"}}
	go s.answer("Stripe", md["tenant"], reply)
}

// verifyStripe checks a Stripe-Signature header (t=…,v1=…): the HMAC-SHA256
// of "t.body" with the endpoint's secret, made within five minutes.
func verifyStripe(header string, body []byte, secret string, now time.Time) error {
	if secret == "" {
		return errors.New("no webhook secret: set STRIPE_WEBHOOK_SECRET")
	}
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	at, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return errors.New("the Stripe-Signature header has no t or v1")
	}
	if d := now.Sub(time.Unix(at, 0)); d > 5*time.Minute || d < -5*time.Minute {
		return errors.New("the Stripe event is too old")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	want := fmt.Sprintf("%x", mac.Sum(nil))
	for _, s := range sigs {
		if hmac.Equal([]byte(s), []byte(want)) {
			return nil
		}
	}
	return errors.New("the Stripe signature does not match")
}

// signStripe is a Stripe-Signature header for a body, as Stripe signs it.
func signStripe(body []byte, secret string, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	return "t=" + ts + ",v1=" + fmt.Sprintf("%x", mac.Sum(nil))
}
