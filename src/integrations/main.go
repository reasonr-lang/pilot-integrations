// Command fareline-integrations is the Fareline integration service by the
// engine contract (reasonrd openapi --integrations ../../.deps/pilot-model/src):
// address search (Geocoder.suggest) on Photon and routes (Routing.route)
// on OSRM, both on the OpenStreetMap extract of the metro area; riders'
// cards and the payments of card rides (Stripe) on the Stripe API — an
// account's test mode with STRIPE_SECRET_KEY, or stripe-mock (--stripe).
// Requests the engine sends are answered with model API commands with the
// system's token: with --keycloak — its service account's in the tenant's
// realm (client credentials; the secrets come from REASONR_SYSTEMS_SECRET,
// as reasonr-auth's realm makes them); without — signed by
// FARELINE_JWT_SECRET, the secret shared with the engine's auth: jwt; with
// --test-auth — the test mode header (reasonrd dev). Stripe's events come to /stripe/webhook, signed with
// STRIPE_WEBHOOK_SECRET. The call center's PBX (Pbx) is FreeSWITCH on its
// event socket (--pbx, the password FARELINE_ESL_PASSWORD): the service
// drives its calls and reports their events to the model.
//
//	fareline-integrations --photon http://localhost:2322 --osrm http://localhost:5000
//	reasonrd dev --integrations Geocoder=http://localhost:8090,Routing=http://localhost:8090,Stripe=http://localhost:8090 src
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func main() {
	listen := flag.String("listen", ":8090", "the service address")
	engine := flag.String("engine", "http://localhost:8080", "the engine API address")
	photon := flag.String("photon", "http://localhost:2322", "Photon, the address search")
	osrm := flag.String("osrm", "http://localhost:5000", "OSRM, the routes")
	near := flag.String("near", "30.2672,-97.7431", "lat,lon: the address search prefers places near it; empty — anywhere")
	stripe := flag.String("stripe", "https://api.stripe.com", "the Stripe API: Stripe, or stripe-mock (http://localhost:12111)")
	stripeMock := flag.Bool("stripe-mock", false, "the Stripe API is stripe-mock: its fixed answers are the outcomes asked for")
	testAuth := flag.Bool("test-auth", false, "answer the engine in test mode (reasonrd dev): without FARELINE_JWT_SECRET")
	keycloak := flag.String("keycloak", "", "Keycloak's address: answer as the systems' service accounts in each tenant's realm, by REASONR_SYSTEMS_SECRET")
	pbxAddr := flag.String("pbx", "", "FreeSWITCH's event socket (localhost:8021); empty — the Pbx system's requests are not answered")
	pbxTenant := flag.String("pbx-tenant", "default", "the company whose lines the PBX serves")
	pbxAgents := flag.String("pbx-agents", "[media_webrtc=true]user/%s@fareline.local", "the dial string of an agent's softphone, %s the extension: a browser's, over WebRTC")
	pbxPhones := flag.String("pbx-phones", "loopback/%s/phones", "the dial string of a phone, %s the number: a carrier's gateway (sofia/gateway/carrier/%s) or, without one, the PBX's test phones")
	matching := flag.Bool("robot", true, "answer the Matching system's requests: the dispatch robot on the engine's queries and OSRM")
	zoneName := flag.String("zone", "America/Chicago", "the company's time zone: the robot's speed of the night")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	secret := os.Getenv("FARELINE_JWT_SECRET")
	s, err := newService(*engine, secret, *photon, *osrm, *near, log)
	if err == nil {
		s.WebhookSecret = os.Getenv("STRIPE_WEBHOOK_SECRET")
		if key := os.Getenv("STRIPE_SECRET_KEY"); key != "" {
			withStripe(s, *stripe, key, *stripeMock)
		} else {
			log.Warn("no STRIPE_SECRET_KEY: Stripe's requests are not answered")
		}
	}
	if err == nil && *keycloak != "" {
		master := os.Getenv("REASONR_SYSTEMS_SECRET")
		if master == "" {
			err = fmt.Errorf("--keycloak needs REASONR_SYSTEMS_SECRET")
		}
		s.Keycloak = &clientCredentials{keycloak: *keycloak, master: []byte(master), client: &http.Client{Timeout: 10 * time.Second}}
	}
	if err == nil && secret == "" && *keycloak == "" && !*testAuth {
		err = fmt.Errorf("set --keycloak, FARELINE_JWT_SECRET or --test-auth")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fareline-integrations:", err)
		os.Exit(2)
	}
	s.TestAuth = *testAuth
	if *matching {
		zone, err := time.LoadLocation(*zoneName)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fareline-integrations: --zone:", err)
			os.Exit(2)
		}
		withRobot(s, *osrm, zone)
	}
	if *pbxAddr != "" {
		p := newPBX(s, *pbxTenant, *pbxAddr, os.Getenv("FARELINE_ESL_PASSWORD"), *pbxAgents, *pbxPhones)
		withPBX(s, p)
		go p.Run(context.Background())
	}
	log.Info("the Fareline integration service", "listen", *listen, "engine", *engine, "photon", *photon, "osrm", *osrm, "stripe", *stripe)
	if err := http.ListenAndServe(*listen, s); err != nil {
		fmt.Fprintln(os.Stderr, "fareline-integrations:", err)
		os.Exit(1)
	}
}

// newService builds the service with the Geocoder and Routing systems.
func newService(engine, secret, photon, osrm, near string, log *slog.Logger) (*Service, error) {
	client := &http.Client{Timeout: 1500 * time.Millisecond} // the engine waits 2 s for an external query
	g := &geocoder{url: photon, limit: 5, client: client}
	if near != "" {
		lat, lon, ok := strings.Cut(near, ",")
		la, err1 := strconv.ParseFloat(strings.TrimSpace(lat), 64)
		lo, err2 := strconv.ParseFloat(strings.TrimSpace(lon), 64)
		if !ok || err1 != nil || err2 != nil {
			return nil, fmt.Errorf("--near: %q is not lat,lon", near)
		}
		g.near = &Place{Lat: la, Lon: lo}
	}
	r := &router{url: osrm, client: client}
	return &Service{
		Engine: engine,
		Secret: []byte(secret),
		Roles:  map[string]string{"Geocoder": "geocoder", "Routing": "routing"},
		Queries: map[string]QueryHandler{
			"Geocoder/suggest": g.suggest,
			"Geocoder/reverse": g.reverse,
			"Routing/route":    r.route,
		},
		Log: log,
	}, nil
}

// withStripe answers the Stripe system's requests on the Stripe API at
// url with the secret key; mock — the API is stripe-mock.
func withStripe(s *Service, url, key string, mock bool) {
	p := &payments{url: url, key: key, client: &http.Client{Timeout: 20 * time.Second}, mock: mock}
	s.Roles["Stripe"] = "stripe"
	if s.Handlers == nil {
		s.Handlers = map[string]Handler{}
	}
	s.Handlers["Stripe/attachCard"] = p.attachCard
	s.Handlers["Stripe/authorize"] = p.authorize
	s.Handlers["Stripe/capture"] = p.capture
	s.Handlers["Stripe/cancel"] = p.cancel
	s.Handlers["Stripe/refund"] = p.refund
	s.Handlers["Stripe/charge"] = p.charge
}
