package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// stripeStub is the part of the Stripe API the service calls, as Stripe's
// test mode answers for its test payment methods: pm_card_chargeDeclined
// is declined when attached, pm_card_visa_chargeDeclined when charged. A
// payment intent is a hold (a manual capture) or a charge captured at
// once.
type stripeStub struct {
	*httptest.Server
	mu       sync.Mutex
	n        int
	amounts  map[string]string // intent → amount
	calls    []string          // "POST /v1/…" in order
	idem     map[string]int    // Idempotency-Key → calls
	cancels  []string
	captured map[string]string
	owners   []string // the customers' metadata: "rider r1", "driver d1"
}

func newStripeStub(t *testing.T) *stripeStub {
	s := &stripeStub{amounts: map[string]string{}, idem: map[string]int{}, captured: map[string]string{}}
	card := func(w http.ResponseWriter, status int, msg string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"type":"card_error","code":"card_declined","message":%q}}`, msg)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key, _, _ := r.BasicAuth(); key != "sk_test_stub" {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"Invalid API Key provided"}}`)
			return
		}
		_ = r.ParseForm()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, r.Method+" "+r.URL.Path)
		s.idem[r.Header.Get("Idempotency-Key")]++
		s.n++
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case r.URL.Path == "/v1/customers":
			for _, k := range []string{"rider", "driver"} {
				if v := r.Form.Get("metadata[" + k + "]"); v != "" {
					s.owners = append(s.owners, k+" "+v)
				}
			}
			fmt.Fprintf(w, `{"id":"cus_stub_%d"}`, s.n)
		case len(parts) == 4 && parts[1] == "payment_methods" && parts[3] == "attach":
			if parts[2] == "pm_card_chargeDeclined" {
				card(w, http.StatusPaymentRequired, "Your card was declined.")
				return
			}
			fmt.Fprint(w, `{"id":"`+parts[2]+`","card":{"brand":"visa","last4":"4242","exp_month":12,"exp_year":2030}}`)
		case r.URL.Path == "/v1/payment_intents":
			if r.Form.Get("payment_method") == "pm_card_visa_chargeDeclined" {
				card(w, http.StatusPaymentRequired, "Your card was declined.")
				return
			}
			if r.Form.Get("confirm") != "true" || r.Form.Get("off_session") != "true" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"not confirmed off session"}}`)
				return
			}
			id := fmt.Sprintf("pi_stub_%d", s.n)
			s.amounts[id] = r.Form.Get("amount")
			status := "succeeded"
			if r.Form.Get("capture_method") == "manual" {
				status = "requires_capture"
			}
			fmt.Fprintf(w, `{"id":%q,"status":%q,"amount":%s}`, id, status, r.Form.Get("amount"))
		case len(parts) == 4 && parts[1] == "payment_intents" && parts[3] == "capture":
			s.captured[parts[2]] = r.Form.Get("amount_to_capture")
			fmt.Fprintf(w, `{"id":%q,"status":"succeeded","amount_received":%s}`, parts[2], r.Form.Get("amount_to_capture"))
		case len(parts) == 4 && parts[1] == "payment_intents" && parts[3] == "cancel":
			s.cancels = append(s.cancels, parts[2])
			fmt.Fprintf(w, `{"id":%q,"status":"canceled"}`, parts[2])
		case r.URL.Path == "/v1/refunds":
			fmt.Fprintf(w, `{"id":"re_stub","amount":%s,"status":"succeeded"}`, r.Form.Get("amount"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *stripeStub) canceled() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cancels...)
}

func stubPayments(url string) *payments {
	return &payments{url: url, key: "sk_test_stub", client: &http.Client{Timeout: 5 * time.Second}}
}

func onRequest(tenant, key string) context.Context {
	return context.WithValue(context.Background(), requestKey{}, request{tenant: tenant, key: key})
}

// TestStripeRequests: each request of Payments.Stripe on the Stripe API
// and the model command it answers with.
func TestStripeRequests(t *testing.T) {
	stub := newStripeStub(t)
	p := stubPayments(stub.URL)
	ctx := onRequest("default", "req-1")
	for _, c := range []struct {
		name string
		h    Handler
		body string
		path string
		args string
	}{
		{"a first card makes the customer", p.attachCard, `{"cardId":"c1","customer":"","riderId":"r1","paymentMethod":"pm_card_visa"}`,
			"/api/Payments.Card/c1/CardAttached", `{"cardBrand":"visa","cardLast4":"4242","customer":"cus_stub_1","expMonth":12,"expYear":2030}`},
		{"a declined card", p.attachCard, `{"cardId":"c2","customer":"cus_1","riderId":"r1","paymentMethod":"pm_card_chargeDeclined"}`,
			"/api/Payments.Card/c2/CardDeclined", `{"declineReason":"Your card was declined."}`},
		{"a hold", p.authorize, `{"paymentId":"p1","customer":"cus_1","paymentMethod":"pm_card_visa","cents":2516}`,
			"/api/Payments.Payment/p1/Authorized", `{"paymentIntent":"pi_stub_4"}`},
		{"a hold declined", p.authorize, `{"paymentId":"p2","customer":"cus_1","paymentMethod":"pm_card_visa_chargeDeclined","cents":2516}`,
			"/api/Payments.Payment/p2/Declined", `{"declineReason":"Your card was declined."}`},
		{"a capture", p.capture, `{"paymentId":"p1","intent":"pi_stub_4","cents":2516}`,
			"/api/Payments.Payment/p1/Captured", `{"capturedAmount":"25.16"}`},
		{"a refund", p.refund, `{"paymentId":"p1","intent":"pi_stub_4","cents":1000}`,
			"/api/Payments.Payment/p1/Refunded", `{"refundedAmount":"10.00"}`},
		{"a driver's first card makes their customer", p.attachCard, `{"cardId":"c3","customer":"","driverId":"d1","paymentMethod":"pm_card_visa"}`,
			"/api/Payments.Card/c3/CardAttached", `{"cardBrand":"visa","cardLast4":"4242","customer":"cus_stub_8","expMonth":12,"expYear":2030}`},
		{"a top-up", p.charge, `{"topUpId":"t1","customer":"cus_stub_8","paymentMethod":"pm_card_visa","cents":4000}`,
			"/api/Payments.TopUp/t1/Charged", `{"paymentIntent":"pi_stub_10"}`},
		{"a top-up declined", p.charge, `{"topUpId":"t2","customer":"cus_stub_8","paymentMethod":"pm_card_visa_chargeDeclined","cents":4000}`,
			"/api/Payments.TopUp/t2/ChargeDeclined", `{"declineReason":"Your card was declined."}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			reply, err := c.h(ctx, []byte(c.body))
			if err != nil {
				t.Fatal(err)
			}
			args, _ := json.Marshal(reply.Args)
			if reply.Path != c.path || string(args) != c.args {
				t.Errorf("got %s %s, want %s %s", reply.Path, args, c.path, c.args)
			}
		})
	}
	if reply, err := p.cancel(ctx, []byte(`{"paymentId":"p1","intent":"pi_stub_9","cents":0}`)); err != nil || reply != nil {
		t.Errorf("a cancel needs no answer: %v %v", reply, err)
	}
	if got := stub.canceled(); len(got) != 1 || got[0] != "pi_stub_9" {
		t.Errorf("the hold released: %v", got)
	}
	if got := strings.Join(stub.owners, ", "); got != "rider r1, driver d1" {
		t.Errorf("the customers' owners: %s", got)
	}
}

// TestStripeFault: a fault of Stripe is no decline: the request is left to
// the model's timeout.
func TestStripeFault(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"type":"api_error","message":"Stripe is down"}}`)
	}))
	defer down.Close()
	reply, err := stubPayments(down.URL).authorize(onRequest("default", "k"),
		[]byte(`{"paymentId":"p1","customer":"cus_1","paymentMethod":"pm_card_visa","cents":100}`))
	if err == nil || reply != nil {
		t.Errorf("a fault answered %v, %v", reply, err)
	}
}

// TestStripeWebhook: an event is taken only with the endpoint's signature,
// made within five minutes.
func TestStripeWebhook(t *testing.T) {
	body := []byte(`{"type":"payment_intent.succeeded","data":{"object":{"id":"pi_1","metadata":{}}}}`)
	now := time.Now()
	if err := verifyStripe(signStripe(body, "whsec_1", now), body, "whsec_1", now); err != nil {
		t.Errorf("a signed event: %v", err)
	}
	if err := verifyStripe(signStripe(body, "whsec_2", now), body, "whsec_1", now); err == nil {
		t.Error("another endpoint's signature is taken")
	}
	if err := verifyStripe(signStripe(body, "whsec_1", now.Add(-10*time.Minute)), body, "whsec_1", now); err == nil {
		t.Error("an old event is taken")
	}
	s := &Service{WebhookSecret: "whsec_1", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	req := httptest.NewRequest(http.MethodPost, "/stripe/webhook", strings.NewReader(string(body)))
	req.Header.Set("Stripe-Signature", "t=1,v1=00")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("an unsigned event: %d", w.Code)
	}
}

// TestCardRide: the Fareline model on reasonrd dev with this service for
// Stripe (on a stub of the Stripe API; STRIPE_MOCK — stripe-mock's address;
// STRIPE_SECRET_KEY — an account's test mode at api.stripe.com) and the
// map: a rider signs up, saves a card, books a ride by card and Stripe
// holds the fare; the rider cancels and the hold is released.
func TestCardRide(t *testing.T) {
	bin := reasonrd(t)
	src := model(t)
	photon, osrm := photonStub(t, nil), osrmStub(t)
	defer photon.Close()
	defer osrm.Close()
	api, key, mock, stub := "", "", false, (*stripeStub)(nil)
	switch {
	case os.Getenv("STRIPE_SECRET_KEY") != "":
		api, key = "https://api.stripe.com", os.Getenv("STRIPE_SECRET_KEY")
	case os.Getenv("STRIPE_MOCK") != "":
		api, key, mock = os.Getenv("STRIPE_MOCK"), "sk_test_123", true
	default:
		stub = newStripeStub(t)
		api, key = stub.URL, "sk_test_stub"
	}
	addr := freeAddr(t)
	engine := "http://" + addr
	svc, err := newService(engine, "", photon.URL, osrm.URL, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	svc.TestAuth = true
	withStripe(svc, api, key, mock)
	integrations := httptest.NewServer(svc)
	defer integrations.Close()
	run(t, engine, bin, "dev", "--listen", addr, "--watch", "0",
		"--integrations", "Geocoder="+integrations.URL+",Routing="+integrations.URL+",Stripe="+integrations.URL, src)
	admin := "Test role=admin"
	rider := "Test actor=Auth.User:7a1b2c3d-0000-4000-8000-000000000001"
	call(t, engine, "/app/Office/Pricing.Rates/RateCard.Set", admin,
		`{"target":"economy","args":{"baseFare":"3","perMile":"1.5","perMinute":"0.3","minimumFare":"8"}}`)
	accepted(t, call(t, engine, "/app/Rider/Riders.RiderAccount/Rider.SignUp", rider,
		`{"target":"7a1b2c3d-0000-4000-8000-000000000001","args":{"riderName":"Sophia Reed","riderPhone":"+15125550140"}}`))
	accepted(t, call(t, engine, "/app/Rider/Payments.RiderCards/Card.Add", rider, `{"args":{"paymentMethod":"pm_card_visa"}}`))
	waitFor(t, func() bool {
		return strings.Contains(screen(t, engine, "/app/Rider/Payments.RiderCards", rider), `"status":"active"`)
	},
		"the card is saved")
	out := call(t, engine, "/app/Rider/Booking.RiderHome/Ride.Request", rider,
		`{"args":{"pickupAddress":"Texas Capitol","dropoffAddress":"Airport","vehicleClass":"economy","paidBy":"card"}}`)
	ride := accepted(t, out)
	waitFor(t, func() bool {
		return strings.Contains(screen(t, engine, "/app/Rider/Booking.RiderRide?rideId="+ride, rider), `"payment":"authorized"`)
	}, "the fare is held")
	accepted(t, call(t, engine, "/app/Rider/Booking.RiderRide/Ride.Withdraw", rider, `{"target":"`+ride+`"}`))
	waitFor(t, func() bool {
		return strings.Contains(screen(t, engine, "/app/Rider/Booking.RiderRide?rideId="+ride, rider), `"payment":"released"`)
	}, "the hold is released")
	if stub != nil {
		waitFor(t, func() bool { return len(stub.canceled()) == 1 }, "Stripe cancels the intent")
	}
}

// TestDriverTopUp: the Fareline model on reasonrd dev with this service for
// Stripe (as TestCardRide): a driver saves a card in the driver app and
// tops the balance up by it; Stripe charges the card at once, and the
// ledger of the driver's account has the top-up.
func TestDriverTopUp(t *testing.T) {
	bin := reasonrd(t)
	src := model(t)
	api, key, mock, stub := "", "", false, (*stripeStub)(nil)
	switch {
	case os.Getenv("STRIPE_SECRET_KEY") != "":
		api, key = "https://api.stripe.com", os.Getenv("STRIPE_SECRET_KEY")
	case os.Getenv("STRIPE_MOCK") != "":
		api, key, mock = os.Getenv("STRIPE_MOCK"), "sk_test_123", true
	default:
		stub = newStripeStub(t)
		api, key = stub.URL, "sk_test_stub"
	}
	addr := freeAddr(t)
	engine := "http://" + addr
	svc, err := newService(engine, "", "", "", "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	svc.TestAuth = true
	withStripe(svc, api, key, mock)
	integrations := httptest.NewServer(svc)
	defer integrations.Close()
	run(t, engine, bin, "dev", "--listen", addr, "--watch", "0", "--integrations", "Stripe="+integrations.URL, src)
	driver := "Test actor=Auth.User:7a1b2c3d-0000-4000-8000-000000000002"
	accepted(t, call(t, engine, "/app/Driver/Payments.DriverTopUp/Card.AddDriverCard", driver, `{"args":{"paymentMethod":"pm_card_visa"}}`))
	waitFor(t, func() bool {
		return strings.Contains(screen(t, engine, "/app/Driver/Payments.DriverTopUp", driver), `"status":"active"`)
	}, "the card is saved")
	accepted(t, call(t, engine, "/app/Driver/Payments.DriverTopUp/TopUp.Charge", driver, `{"args":{"topUpAmount":"40"}}`))
	waitFor(t, func() bool {
		return strings.Contains(screen(t, engine, "/app/Driver/Payments.DriverTopUp", driver), `"status":"paid"`)
	}, "Stripe charges the card")
	waitFor(t, func() bool {
		return strings.Contains(screen(t, engine, "/app/Driver/Billing.Balance", driver), `"category":"Card top-up"`)
	}, "the ledger has the top-up")
	if stub != nil {
		if got := strings.Join(stub.owners, ", "); got != "driver 7a1b2c3d-0000-4000-8000-000000000002" {
			t.Errorf("the customer's owner: %s", got)
		}
	}
}

// accepted is the identifier of a place command the engine accepted.
func accepted(t *testing.T, out []byte) string {
	t.Helper()
	var r struct{ Status, ID string }
	if err := json.Unmarshal(out, &r); err != nil || r.Status != "accepted" {
		t.Fatalf("not accepted: %s", out)
	}
	return r.ID
}

func screen(t *testing.T, engine, path, auth string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, engine+path, nil)
	req.Header.Set("Authorization", auth)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func waitFor(t *testing.T, ok func() bool, what string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not in 10 s", what)
		}
	}
}
