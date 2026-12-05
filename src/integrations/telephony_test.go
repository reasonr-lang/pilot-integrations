package main

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// TestTelephony: the call center against FreeSWITCH (make pbx; FREESWITCH
// is its event socket, localhost:8021): the model on reasonrd with this
// service as the Pbx system. Riders' and drivers' phones are the PBX's
// loopback channels into its test context "phones"; the agent's softphone
// is one into "softphones", which answers at once. A stranger's call
// reaches the agent; a rider cancels a ride by pressing 1, then 0; the
// agent adds a driver to the conversation and leaves the rider and the
// driver talking. With FREESWITCH_RECORDINGS (the PBX's recordings
// directory as this test sees it) the conversation's recording is uploaded.
func TestTelephony(t *testing.T) {
	c := newCallCenter(t, "", "loopback/%s/softphones")
	engine, admin, agent, ann, phones := c.engine, c.admin, c.agent, c.ann, c.phones
	records := os.Getenv("FREESWITCH_RECORDINGS")
	desk := c.desk
	accepted(t, call(t, engine, "/app/Office/Telephony.AgentDesk/Agent.StartShift", agent, `{"target":"`+ann+`"}`))
	waitFor(t, desk("away"), "the softphone is in the agent's conference")
	accepted(t, call(t, engine, "/app/Office/Telephony.AgentDesk/Agent.GoAvailable", agent, `{"target":"`+ann+`"}`))
	waitFor(t, desk("available"), "the agent takes calls")

	dialIn := c.dialIn
	calls := func(text string) func() bool {
		return func() bool {
			return strings.Contains(screen(t, engine, "/app/Office/Telephony.Calls", admin), text)
		}
	}

	t.Run("a stranger's call reaches the agent", func(t *testing.T) {
		stranger := dialIn("+15125550177")
		waitFor(t, desk("ringing"), "the agent's phone rings")
		accepted(t, call(t, engine, "/app/Office/Telephony.AgentDesk/Agent.Answer", agent, `{"target":"`+ann+`"}`))
		waitFor(t, desk("talking"), "the caller joins the agent")
		if parties := screen(t, engine, "/app/Office/Telephony.AgentDesk", agent); !strings.Contains(parties, "+15125550177") {
			t.Errorf("the desk does not show the caller: %s", parties)
		}
		if _, err := phones.API("uuid_kill " + stranger); err != nil {
			t.Fatal(err)
		}
		waitFor(t, desk("available"), "the conversation ends")
		if records != "" {
			waitFor(t, func() bool {
				return strings.Contains(screen(t, engine, "/app/Office/Telephony.Recordings", admin), `"audio":{`)
			}, "the recording is uploaded")
		}
	})

	t.Run("a rider cancels a ride by phone", func(t *testing.T) {
		accepted(t, call(t, engine, "/app/Office/Telephony.AgentDesk/Agent.GoAway", agent, `{"target":"`+ann+`"}`))
		call(t, engine, "/app/Office/Pricing.Rates/RateCard.Set", admin,
			`{"target":"economy","args":{"baseFare":"3","perMile":"1.5","perMinute":"0.3","minimumFare":"8"}}`)
		ride := accepted(t, call(t, engine, "/app/Office/Booking.BookRide/Ride.Book", admin,
			`{"args":{"riderName":"Emma Wilson","riderPhone":"+15125550123","pickupAddress":"Texas Capitol","dropoffAddress":"Airport","vehicleClass":"economy"}}`))
		emma := dialIn("+15125550123")
		waitFor(t, calls(`"status":"riderMenu"`), "the rider hears the menu")
		if _, err := phones.API("uuid_send_dtmf " + emma + " 1"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, calls(`"status":"confirmCancel"`), "the rider is asked to confirm")
		if _, err := phones.API("uuid_send_dtmf " + emma + " 0"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool {
			return strings.Contains(screen(t, engine, "/app/Office/Booking.RideCard?rideId="+ride, admin), `"status":"cancelled"`)
		}, "the ride is cancelled")
		waitFor(t, calls(`"outcome":"Cancelled the ride by phone"`), "the call says goodbye and ends")
	})

	t.Run("the agent leaves the rider and the driver talking", func(t *testing.T) {
		accepted(t, call(t, engine, "/app/Office/Telephony.AgentDesk/Agent.GoAvailable", agent, `{"target":"`+ann+`"}`))
		rider := dialIn("+15125550140")
		waitFor(t, desk("ringing"), "the agent's phone rings")
		accepted(t, call(t, engine, "/app/Office/Telephony.AgentDesk/Agent.Answer", agent, `{"target":"`+ann+`"}`))
		waitFor(t, desk("talking"), "the rider joins the agent")
		accepted(t, call(t, engine, "/app/Office/Telephony.AgentDesk/Agent.Dial", agent,
			`{"target":"`+ann+`","args":{"number":"+15125550101"}}`))
		waitFor(t, desk("conference"), "the driver answers: a conference of three")
		accepted(t, call(t, engine, "/app/Office/Telephony.AgentDesk/Agent.HandOff", agent, `{"target":"`+ann+`"}`))
		waitFor(t, desk("available"), "the agent is free")
		waitFor(t, calls(`"status":"direct"`), "the rider and the driver talk")
		room := ""
		waitFor(t, func() bool {
			out, _ := phones.API("conference list")
			for _, l := range strings.Split(out, "\n") {
				if strings.HasPrefix(l, "+OK Conference call-") && strings.Contains(l, "2 members") {
					room = l
				}
			}
			return room != ""
		}, "the rider and the driver are in their own conference")
		if _, err := phones.API("uuid_kill " + rider); err != nil {
			t.Fatal(err)
		}
		waitFor(t, calls(`"outcome":"The conversation ended"`), "the call ends")
		if strings.Contains(screen(t, engine, "/app/Office/Telephony.Calls", admin), `"phone":"+15125550100"`) {
			t.Error("the driver's phone made a call of its own")
		}
	})
}

// callCenter is the model on reasonrd with this service as the Pbx system
// on FreeSWITCH (FREESWITCH, its event socket): the line +15125550100, the
// queue Bookings, the agent Ann Baker with the extension 1001, invited and
// enlisted by the office. ui is a web build for reasonrd's --ui ("" — its
// own); agents is the dial string of the agent's softphone.
type callCenter struct {
	engine, admin, agent, ann string
	phones                    *esl
	ctx                       context.Context
	t                         *testing.T
}

func newCallCenter(t *testing.T, ui, agents string) *callCenter {
	t.Helper()
	fs := os.Getenv("FREESWITCH")
	if fs == "" {
		t.Skip("FREESWITCH: the PBX's event socket (make pbx)")
	}
	password := os.Getenv("FARELINE_ESL_PASSWORD")
	if password == "" {
		password = "ClueCon"
	}
	bin := reasonrd(t)
	src := model(t)
	photon, osrm := photonStub(t, nil), osrmStub(t)
	t.Cleanup(photon.Close)
	t.Cleanup(osrm.Close)
	addr := freeAddr(t)
	engine := "http://" + addr
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	svc, err := newService(engine, "", photon.URL, osrm.URL, "", log)
	if err != nil {
		t.Fatal(err)
	}
	svc.TestAuth = true
	p := newPBX(svc, "default", fs, password, agents, "loopback/%s/phones", "/var/lib/freeswitch/recordings", os.Getenv("FREESWITCH_RECORDINGS"))
	withPBX(svc, p)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go p.Run(ctx)
	integrations := httptest.NewServer(svc)
	t.Cleanup(integrations.Close)
	args := []string{"dev", "--listen", addr, "--watch", "0",
		"--integrations", "Geocoder=" + integrations.URL + ",Routing=" + integrations.URL + ",Pbx=" + integrations.URL}
	if ui != "" {
		args = append(args, "--ui", ui)
	}
	run(t, engine, bin, append(args, src)...)
	phones, err := dialESL(ctx, fs, password)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { phones.Close() })
	c := &callCenter{engine: engine, admin: "Test role=admin", ann: uuidv4(), phones: phones, ctx: ctx, t: t}
	c.agent = "Test actor=Auth.User:" + c.ann
	line, queue, invitation := uuidv4(), uuidv4(), uuidv4()
	accepted(t, call(t, engine, "/app/Office/Telephony.PhoneLines/PhoneLine.Add", c.admin,
		`{"target":"`+line+`","args":{"lineName":"Austin","lineNumber":"+15125550100","lineGreeting":"Thank you for calling Fareline."}}`))
	accepted(t, call(t, engine, "/app/Office/Telephony.CallQueues/CallQueue.Add", c.admin,
		`{"target":"`+queue+`","args":{"queueName":"Bookings","queueLines":[{"line":"`+line+`","bookings":true,"riders":true}],"takeDrivers":true}}`))
	accepted(t, call(t, engine, "/app/Office/Organization.Invitations/Invitation.Invite", c.admin,
		`{"target":"`+invitation+`","args":{"personName":"Ann Baker","withRoles":[]}}`))
	accepted(t, call(t, engine, "/app/Office/Organization.JoinStaff/Invitation.Accept", c.agent, `{"target":"`+invitation+`"}`))
	accepted(t, call(t, engine, "/app/Office/Telephony.AgentCard/Agent.Enlist", c.admin,
		`{"target":"`+c.ann+`","args":{"agentExtension":"1001","agentQueues":["`+queue+`"]}}`))
	return c
}

// desk is whether the agent's desk is in the state.
func (c *callCenter) desk(state string) func() bool {
	return func() bool {
		return strings.Contains(screen(c.t, c.engine, "/app/Office/Telephony.AgentDesk", c.agent), `"desk":"`+state+`"`)
	}
}

// dialIn calls the line from a phone: its channel in the PBX is the test's
// to press keys on and hang up.
func (c *callCenter) dialIn(from string) string {
	phone := uuidv4()
	go func() {
		_, _ = c.phones.BgAPI(c.ctx, "originate {origination_uuid="+phone+",origination_caller_id_number="+from+"}loopback/+15125550100/lines &park()")
	}()
	return phone
}

// uuidv4 is a random identifier the test gives a new record.
func uuidv4() string { return newUUID() }
