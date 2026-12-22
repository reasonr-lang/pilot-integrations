# Pilot: integrations

The integrators' part: the `fareline-integrations` service — address search (`Geocoder.suggest`) on [Photon](https://github.com/komoot/photon) and routes (`Routing.route`) on [OSRM](https://project-osrm.org), both on OpenStreetMap data of the Austin metro area; riders' cards and the payments of card rides, drivers' top-ups (`Stripe`) on the [Stripe API](https://docs.stripe.com/api); the call center's PBX (`Pbx`) on FreeSWITCH; the dispatch robot (`Matching`), a Go port of the legacy one, on the engine's queries and OSRM. Integrators read the model ([pilot-model](https://github.com/reasonr-lang/pilot-model)) but do not edit it: `make deps` checks out the version the service is built against (`MODEL` in the Makefile) into `.deps/pilot-model` and puts its modules into the module cache; `PILOT_MODEL=<a checkout>` takes another one. The engine builds the service contract from the model:

```sh
reasonrd openapi --integrations .deps/pilot-model/src
```

The service answers the engine's external queries at once: `POST /queries/{System}/{query}` with the engine's JWT (checked against the engine's `/.well-known/jwks.json`), the arguments and the answer in JSON. It also takes the engine's requests (`POST /requests/{System}/{request}`, answered with a model API command from the system's role), and Stripe's events (`POST /stripe/webhook`, signed with `STRIPE_WEBHOOK_SECRET`).

| System | Query | Backend |
|---|---|---|
| `Geocoder` | `suggest(text)`: up to five places, near `--near` (Austin's center) | Photon `/api` |
| `Routing` | `route(from, to)`: meters and seconds by road | OSRM `/route/v1/driving` |

| System | Request | Stripe | Answer |
|---|---|---|---|
| `Stripe` | `attachCard`: a card the card form made | a customer for the rider's or the driver's first card, `POST /v1/payment_methods/{pm}/attach` | `Card.CardAttached` (brand, last digits, expiry) or `CardDeclined` |
| | `authorize`: hold a ride's fare | `POST /v1/payment_intents` confirmed off session with a manual capture | `Payment.Authorized` or `Declined` |
| | `capture`: the ride is completed | `POST /v1/payment_intents/{id}/capture` | `Payment.Captured` or `CaptureFailed` |
| | `cancel`: the ride is cancelled | `POST /v1/payment_intents/{id}/cancel` | — |
| | `refund`: the office gives an amount back | `POST /v1/refunds` | `Payment.Refunded` |
| | `charge`: a driver tops their balance up | `POST /v1/payment_intents` confirmed off session, captured at once | `TopUp.Charged` or `ChargeDeclined` |

Stripe's card errors are the model's declines; a fault of Stripe or the network is left to the model's timeouts (two minutes for a card, a hold or a top-up). The engine's request key is Stripe's `Idempotency-Key`, so a repeated request charges nothing twice. A hold Stripe releases by itself (`payment_intent.canceled`, an authorization older than seven days) is the payment's decline. `STRIPE_SECRET_KEY` is an account's secret key (`sk_test_…` in test mode, where the card form offers Stripe's test cards); `--stripe http://localhost:12111 --stripe-mock` runs on [stripe-mock](https://github.com/stripe/stripe-mock), which checks the requests against Stripe's specification and answers fixed objects.

The map: `make map` downloads the metro area's extract (BBBike) and prepares the OSRM graph in `data/`; `docker compose up -d` starts OSRM, Photon (its US index downloads on the first start) and the service.

```sh
make map && docker compose up -d
reasonrd dev --integrations Geocoder=http://localhost:8090,Routing=http://localhost:8090 .deps/pilot-model/src
```

Without Docker, the service runs against any Photon and OSRM:

```sh
(cd src/integrations && go run . --test-auth --photon http://localhost:2322 --osrm http://localhost:5000)
```

Closer to production is `engine.yaml` (everything in memory, sign-in by JWT, a secret shared with the service):

```sh
export FARELINE_JWT_SECRET=$(openssl rand -hex 32) REASONR_MASTER_KEY=$(openssl rand -base64 32)
export REASONR_INTEGRATIONS_KEY="$(openssl ecparam -name prime256v1 -genkey | openssl pkcs8 -topk8 -nocrypt)"
reasonrd --config engine.yaml --model .deps/pilot-model/src &
(cd src/integrations && go run . --engine http://localhost:8080)
```

In production (`pilot-platform`) the engine signs people and machines in through a Keycloak realm per tenant, and there is no shared secret: with `--keycloak <address>` the service answers as the service account `system-<role>` of the tenant's realm (client credentials). The authentication module's realm makes these accounts with secrets derived from one master secret, `REASONR_SYSTEMS_SECRET`, which the service keeps too. `TestKeycloak` checks it against a running Keycloak and engine:

```sh
(cd src/integrations && FARELINE_KEYCLOAK=http://localhost:8180 FARELINE_ENGINE=http://localhost:8095 \
  REASONR_SYSTEMS_SECRET=… go test -run TestKeycloak)
```

The dispatch robot (`Matching`, `--robot`, on by default) reads the model as the role `matching` and routes by OSRM's table service (`--osrm`); the speed of the night is in the company's time (`--zone`):

| Request | What the robot does | Answer |
|---|---|---|
| `findDriver(jobId, near, lat, lon, rideSeconds, inClass, exclude)` | the units on duty of the class around the pickup (`Unit.Candidates`, H3 rings of about 2 km, then 5 km; a fresh position), not excluded; their routes to the pickup; the legacy robot's filters — a route found, under 5 km, in time for the unit's next ride ahead (the ride's time × 1.3 by day, × 1.1 at night, and the way) — and order: the time to the pickup by 10 seconds, then the unit free longest | `Job.DriverFound` to each in that order until the model accepts one (a unit no longer free or with another offer is refused); `NoDriverFound` |
| `findJob(unitId, near, lat, lon, inClass)` | the jobs of the unit's class that wait around it (`Job.Waiting`), the nearest by road under 5 km first | `Job.DriverFound` of that job for the unit |

The call center's PBX (`Pbx`) is [FreeSWITCH](https://signalwire.com/freeswitch) on its event socket (`--pbx localhost:8021`, the password `FARELINE_ESL_PASSWORD`); `freeswitch/` is its whole configuration. A call to one of the company's lines parks in the dialplan's context `lines`, and its channel's events become the model's commands of the role `pbx` on `Telephony.Channel`; the model's requests become the PBX's commands:

| Request | FreeSWITCH | Answer |
|---|---|---|
| `answer`, `hangup`, `park`, `stopPlaying` | `uuid_answer`, `uuid_kill`, `uuid_park`, `uuid_break` | the channel's events |
| `play(prompts, music)` | `speak` with flite for each prompt, then a hold tone | — |
| `ringAgent` | `originate` the agent's softphone (`--pbx-agents`, a browser's over WebRTC) into the agent's conference | `Channel.Originated` first, the softphone's events; `Agent.SoftphoneFailed` |
| `dial`, `ring` | `originate` a phone (`--pbx-phones`: a carrier's gateway, else the PBX's test phones) into a conference, or parked | `Channel.Originated` first; `Call.DialFailed` |
| `transfer` | `uuid_transfer` into a conference | `Channel.Joined` |
| `hold`, `resume` | `conference … deaf`/`mute`, `undeaf`/`unmute` | — |

| PBX event | Command |
|---|---|
| `CHANNEL_PARK` of a call to a line | `Channel.Parked(from, to)` (`from` is none for a hidden number) |
| `CHANNEL_ANSWER`, `DTMF`, `CHANNEL_HANGUP_COMPLETE` | `Answered`, `Dtmf(digit, from)`, `HungUp(busy)` |
| `conference::maintenance` `add-member` | `Joined(room, memberId)` |

Agents' softphones (pilot-ui's `Softphone`) register over SIP on `ws://<host>:5066` as users 1001–1020 with the password `FARELINE_SIP_PASSWORD`; `EXT_IP` is the address their media reach FreeSWITCH at. `make pbx` runs FreeSWITCH in Docker.

The tests run the service against stubs of Photon, OSRM and the Stripe API, and the model on `reasonrd` from PATH (or `REASONRD`) with this service: an operator books a ride, and its addresses, route and fare come from the map; a rider saves a card, books by card, Stripe holds the fare, and cancelling releases it; a driver saves a card and tops the balance up by it, and the ledger has the top-up; the robot's choices on stubs of the engine and OSRM's table, and the demo "A day of rides" (six drivers, twelve rides), where the robot assigns every ride and the drivers drive them. `STRIPE_MOCK=http://localhost:12111` runs the card ride on stripe-mock, `STRIPE_SECRET_KEY=sk_test_…` on an account's test mode. `make test-pbx` runs the call center against FreeSWITCH (`make pbx` first): a stranger's call reaches the agent, a rider cancels a ride by pressing 1 then 0; with `PILOT_UI` (a pilot-ui web build) an incoming call reaches an agent in Chromium, whose softphone talks to FreeSWITCH over WebRTC.

```sh
make check   # gofmt, vet, staticcheck, the tests (make tools, then make deps: the model and its reasonrd with the pilot's native modules)
make build    # bin/fareline-integrations
make images   # the fareline-integrations image (src/Dockerfile, the context is this directory)
```

A release is a tag `vX.Y.Z`; a new model version is `MODEL` in the Makefile.
