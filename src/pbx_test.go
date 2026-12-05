package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeESL is an event socket: it takes the password ClueCon, answers api
// and sendmsg with +OK, a bgapi with the job's result result(cmd), and
// sends the events the test gives.
type fakeESL struct {
	ln     net.Listener
	mu     sync.Mutex
	conn   net.Conn
	cmds   []string
	result func(cmd string) string
	ready  chan struct{}
}

func newFakeESL(t *testing.T) *fakeESL {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeESL{ln: ln, ready: make(chan struct{}), result: func(string) string { return "+OK" }}
	t.Cleanup(func() { ln.Close() })
	go f.serve()
	return f
}

func (f *fakeESL) serve() {
	conn, err := f.ln.Accept()
	if err != nil {
		return
	}
	f.mu.Lock()
	f.conn = conn
	f.mu.Unlock()
	f.write("Content-Type: auth/request\n\n")
	r := bufio.NewReader(conn)
	jobs := 0
	for {
		var lines []string
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\n")
			if line == "" {
				break
			}
			lines = append(lines, line)
		}
		cmd := strings.Join(lines, "\n")
		f.mu.Lock()
		f.cmds = append(f.cmds, cmd)
		f.mu.Unlock()
		switch {
		case strings.HasPrefix(cmd, "auth "):
			if cmd == "auth ClueCon" {
				f.write("Content-Type: command/reply\nReply-Text: +OK accepted\n\n")
			} else {
				f.write("Content-Type: command/reply\nReply-Text: -ERR invalid\n\n")
			}
		case strings.HasPrefix(cmd, "event "):
			f.write("Content-Type: command/reply\nReply-Text: +OK event listener enabled plain\n\n")
			close(f.ready)
		case strings.HasPrefix(cmd, "api "):
			f.write("Content-Type: api/response\nContent-Length: 3\n\n+OK")
		case strings.HasPrefix(cmd, "bgapi "):
			jobs++
			job := fmt.Sprintf("job-%d", jobs)
			f.write("Content-Type: command/reply\nReply-Text: +OK Job-UUID: " + job + "\nJob-UUID: " + job + "\n\n")
			res := f.result(cmd)
			f.event(map[string]string{"Event-Name": "BACKGROUND_JOB", "Job-UUID": job}, res+"\n")
		default:
			f.write("Content-Type: command/reply\nReply-Text: +OK\n\n")
		}
	}
}

func (f *fakeESL) write(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, _ = io.WriteString(f.conn, s)
}

// event sends a plain event with the headers and an optional body.
func (f *fakeESL) event(h map[string]string, body string) {
	var b strings.Builder
	for k, v := range h {
		b.WriteString(k + ": " + url.QueryEscape(v) + "\n")
	}
	if body != "" {
		fmt.Fprintf(&b, "Content-Length: %d\n\n%s", len(body), body)
	}
	text := b.String()
	f.write(fmt.Sprintf("Content-Type: text/event-plain\nContent-Length: %d\n\n%s", len(text), text))
}

func (f *fakeESL) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cmds...)
}

// engineCalls records the model commands the service sends.
type engineCalls struct {
	mu    sync.Mutex
	calls []string
}

func (e *engineCalls) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	e.calls = append(e.calls, r.URL.Path+" "+strings.TrimSpace(string(b)))
	e.mu.Unlock()
	if r.URL.Path == "/api/files" {
		_, _ = io.WriteString(w, `{"id":"f1","name":"rec.wav","media":"audio/wav","size":48}`)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (e *engineCalls) wait(t *testing.T, n int) []string {
	t.Helper()
	for i := 0; i < 200; i++ {
		e.mu.Lock()
		got := append([]string(nil), e.calls...)
		e.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	t.Fatalf("expected %d model commands, got %v", n, e.calls)
	return nil
}

func pbxFixture(t *testing.T) (*pbx, *fakeESL, *engineCalls) {
	t.Helper()
	esl := newFakeESL(t)
	calls := &engineCalls{}
	engine := httptest.NewServer(calls)
	t.Cleanup(engine.Close)
	s := &Service{Engine: engine.URL, TestAuth: true, Roles: map[string]string{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	p := newPBX(s, "default", esl.ln.Addr().String(), "ClueCon", "user/%s@fareline.local", "loopback/%s/phones", "/recordings", "")
	withPBX(s, p)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go p.Run(ctx)
	select {
	case <-esl.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the service did not subscribe to the events")
	}
	for i := 0; i < 100; i++ {
		if _, err := p.conn(); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return p, esl, calls
}

// TestPBXEvents: an incoming call's events become the channel's commands in
// their order; a channel the model does not know is not reported; a busy
// hang-up says so.
func TestPBXEvents(t *testing.T) {
	_, esl, calls := pbxFixture(t)
	ch := map[string]string{"Unique-ID": "c1", "Call-Direction": "inbound", "Caller-Context": "lines",
		"Caller-Caller-ID-Number": "+15125550177", "Caller-Destination-Number": "+15125550100"}
	with := func(kv ...string) map[string]string {
		h := map[string]string{}
		for k, v := range ch {
			h[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			h[kv[i]] = kv[i+1]
		}
		return h
	}
	esl.event(map[string]string{"Event-Name": "CHANNEL_ANSWER", "Unique-ID": "stranger"}, "")
	esl.event(map[string]string{"Event-Name": "CHANNEL_PARK", "Unique-ID": "phone", "Call-Direction": "inbound", "Caller-Context": "phones"}, "")
	esl.event(with("Event-Name", "CHANNEL_PARK"), "")
	esl.event(with("Event-Name", "CHANNEL_ANSWER"), "")
	esl.event(with("Event-Name", "DTMF", "DTMF-Digit", "1"), "")
	esl.event(with("Event-Name", "CUSTOM", "Event-Subclass", "conference::maintenance", "Action", "add-member", "Conference-Name", "agent-x", "Member-ID", "7"), "")
	esl.event(with("Event-Name", "CHANNEL_HANGUP_COMPLETE", "Hangup-Cause", "USER_BUSY"), "")
	got := calls.wait(t, 5)
	want := []string{
		`/api/Telephony.Channel/c1/Parked {"from":"+15125550177","to":"+15125550100"}`,
		`/api/Telephony.Channel/c1/Answered {}`,
		`/api/Telephony.Channel/c1/Dtmf {"digit":"1","from":"+15125550177"}`,
		`/api/Telephony.Channel/c1/Joined {"memberId":"7","room":"agent-x"}`,
		`/api/Telephony.Channel/c1/HungUp {"busy":true}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("model commands:\n%s\nexpected:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestPBXHiddenCaller: a hidden number parks without from.
func TestPBXHiddenCaller(t *testing.T) {
	_, esl, calls := pbxFixture(t)
	esl.event(map[string]string{"Event-Name": "CHANNEL_PARK", "Unique-ID": "c2", "Call-Direction": "inbound", "Caller-Context": "lines",
		"Caller-Caller-ID-Number": "anonymous", "Caller-Destination-Number": "+15125550100"}, "")
	got := calls.wait(t, 1)
	if got[0] != `/api/Telephony.Channel/c2/Parked {"to":"+15125550100"}` {
		t.Errorf("got %s", got[0])
	}
}

// TestPBXRequests: the model's requests become the PBX's commands.
func TestPBXRequests(t *testing.T) {
	p, esl, _ := pbxFixture(t)
	run := func(h Handler, body string) {
		t.Helper()
		if _, err := h(context.Background(), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	run(p.answer, `{"channelId":"c1"}`)
	run(p.play, `{"channelId":"c1","prompts":["Thank you | for calling."],"music":true}`)
	run(p.stopPlaying, `{"channelId":"c1"}`)
	run(p.transfer, `{"channelId":"c1","conference":"agent-0a"}`)
	run(p.move, `{"channelId":"c1","toConference":"call-in-1"}`)
	run(p.park, `{"channelId":"c1"}`)
	run(p.hangup, `{"channelId":"c1"}`)
	got := strings.Join(esl.commands()[2:], "\n")
	for _, want := range []string{
		"api uuid_answer c1",
		"api uuid_break c1 all",
		"sendmsg c1\ncall-command: execute\nexecute-app-name: speak\nexecute-app-arg: flite|kal|Thank you   for calling.\nevent-lock: true",
		"sendmsg c1\ncall-command: execute\nexecute-app-name: playback\nexecute-app-arg: " + holdMusic + "\nevent-lock: true",
		"api uuid_transfer c1 conference:agent-0a@default inline",
		"api uuid_transfer c1 conference:call-in-1@default inline",
		"api uuid_park c1",
		"api uuid_kill c1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no command %q in:\n%s", want, got)
		}
	}
	if _, err := p.transfer(context.Background(), []byte(`{"channelId":"c1; uuid_kill all","conference":"x"}`)); err == nil {
		t.Error("a channel that is not a uuid is taken")
	}
}

// TestPBXDial: a dialed party's channel is reported to the model before the
// PBX dials it; a dial the PBX cannot make is the call's DialFailed.
func TestPBXDial(t *testing.T) {
	p, esl, calls := pbxFixture(t)
	esl.result = func(cmd string) string {
		if strings.Contains(cmd, "+15125550101") {
			return "-ERR USER_BUSY"
		}
		return "+OK"
	}
	reply, err := p.dial(context.Background(), []byte(`{"callId":"in-1","phone":"+15125550123","callerId":"+15125550100","conference":"call-in-1"}`))
	if err != nil || reply != nil {
		t.Fatal(reply, err)
	}
	got := calls.wait(t, 1)
	var uuid string
	if _, err := fmt.Sscanf(strings.TrimPrefix(got[0], "/api/Telephony.Channel/"), "%36s", &uuid); err != nil || !strings.HasSuffix(got[0], `/Originated {"callId":"in-1"}`) {
		t.Fatalf("not the channel's owner first: %v", got)
	}
	cmds := strings.Join(esl.commands(), "\n")
	want := "bgapi originate {origination_uuid=" + uuid + ",ignore_early_media=true,originate_timeout=60,origination_caller_id_number=+15125550100,origination_caller_id_name=Fareline}loopback/+15125550123/phones &conference(call-in-1@default)"
	if !strings.Contains(cmds, want) {
		t.Errorf("no %q in:\n%s", want, cmds)
	}
	reply, err = p.dial(context.Background(), []byte(`{"callId":"in-2","phone":"+15125550101","callerId":"+15125550100","conference":"call-in-2"}`))
	if err != nil || reply == nil || reply.Path != "/api/Telephony.Call/in-2/DialFailed" {
		t.Fatalf("a busy phone: %+v %v", reply, err)
	}
	if b, _ := json.Marshal(reply.Args); string(b) != `{"cause":"USER_BUSY"}` {
		t.Errorf("the cause: %s", b)
	}
	reply, _ = p.dial(context.Background(), []byte(`{"callId":"in-3","phone":"call me","callerId":"+15125550100","conference":"call-in-3"}`))
	if reply == nil || reply.Path != "/api/Telephony.Call/in-3/DialFailed" {
		t.Errorf("a phone that is not a number is dialed: %+v", reply)
	}
}

// TestPBXRingAgent: the softphone is rung into the agent's conference; a
// softphone the PBX cannot ring is the agent's SoftphoneFailed.
func TestPBXRingAgent(t *testing.T) {
	p, esl, _ := pbxFixture(t)
	esl.result = func(string) string { return "-ERR USER_NOT_REGISTERED" }
	reply, err := p.ringAgent(context.Background(), []byte(`{"agentId":"a1","extension":"1001","conference":"agent-a1"}`))
	if err != nil || reply == nil || reply.Path != "/api/Telephony.Agent/a1/SoftphoneFailed" {
		t.Fatalf("%+v %v", reply, err)
	}
	if cmds := strings.Join(esl.commands(), "\n"); !strings.Contains(cmds, "}user/1001@fareline.local &conference(agent-a1@default)") {
		t.Errorf("not the softphone:\n%s", cmds)
	}
}

// TestPBXHold: holding a member deafens and mutes it in its conference.
func TestPBXHold(t *testing.T) {
	p, esl, calls := pbxFixture(t)
	p.know("c1")
	esl.event(map[string]string{"Event-Name": "CUSTOM", "Event-Subclass": "conference::maintenance", "Action": "add-member",
		"Unique-ID": "c1", "Conference-Name": "agent-a1", "Member-ID": "4"}, "")
	calls.wait(t, 1)
	if _, err := p.hold(context.Background(), []byte(`{"channelId":"c1"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.resume(context.Background(), []byte(`{"channelId":"c1"}`)); err != nil {
		t.Fatal(err)
	}
	cmds := strings.Join(esl.commands(), "\n")
	for _, want := range []string{"api conference agent-a1 deaf 4", "api conference agent-a1 mute 4", "api conference agent-a1 undeaf 4", "api conference agent-a1 unmute 4"} {
		if !strings.Contains(cmds, want) {
			t.Errorf("no %q", want)
		}
	}
	if _, err := p.hold(context.Background(), []byte(`{"channelId":"c9"}`)); err == nil {
		t.Error("a channel in no conference is held")
	}
}
