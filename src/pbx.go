package main

// The Pbx system on FreeSWITCH (the event socket, esl.go). The model's
// requests become the PBX's commands; the PBX's events on the channels the
// model knows become commands of the role pbx on Telephony.Channel, in the
// order the PBX sends them:
//
//	CHANNEL_PARK (a call to a line)   → Channel.Parked(from, to)
//	CHANNEL_ANSWER                    → Channel.Answered
//	DTMF                              → Channel.Dtmf(digit, from)
//	conference::maintenance add-member → Channel.Joined(room, memberId)
//	CHANNEL_HANGUP_COMPLETE           → Channel.HungUp(busy)
//
// A channel the service opens (the agent's softphone, a party dialed for a
// call) is reported with Channel.Originated before the PBX dials it, so the
// model knows whose its events are; a dial the PBX cannot make is
// Call.DialFailed or Agent.SoftphoneFailed. Prompts are the model's text,
// spoken by flite; a recording of a conference is uploaded to the engine's
// files and reported with Recording.Saved.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// pbx answers the Pbx system's requests on FreeSWITCH.
type pbx struct {
	svc    *Service
	tenant string // the company whose lines the PBX serves
	addr   string // the event socket
	pass   string
	// agents is the dial string of an agent's softphone, %s the extension;
	// phones of a rider's or a driver's phone, %s the number.
	agents, phones string
	// records is the directory FreeSWITCH writes recordings to; local the
	// same directory as the service sees it (a shared volume).
	records, local string
	log            *slog.Logger

	mu      sync.Mutex
	esl     *esl
	known   map[string]bool   // the channels the model knows
	members map[string]member // a channel's conference and member id
	files   map[string]string // a recording's file name
}

type member struct{ room, id string }

// linesContext is the dialplan context the company's lines park calls in
// (freeswitch/freeswitch.xml).
const linesContext = "lines"

// pbxEvents are the PBX's events the service turns into commands.
var pbxEvents = []string{"CHANNEL_PARK", "CHANNEL_ANSWER", "CHANNEL_HANGUP_COMPLETE", "DTMF", "CUSTOM", "conference::maintenance"}

func newPBX(svc *Service, tenant, addr, password, agents, phones, records, local string) *pbx {
	return &pbx{
		svc: svc, tenant: tenant, addr: addr, pass: password,
		agents: agents, phones: phones, records: records, local: local,
		log:   svc.Log,
		known: map[string]bool{}, members: map[string]member{}, files: map[string]string{},
	}
}

// withPBX answers the Pbx system's requests on the PBX p.
func withPBX(s *Service, p *pbx) {
	s.Roles["Pbx"] = "pbx"
	if s.Handlers == nil {
		s.Handlers = map[string]Handler{}
	}
	for name, h := range map[string]Handler{
		"answer": p.answer, "play": p.play, "stopPlaying": p.stopPlaying, "hangup": p.hangup, "park": p.park,
		"ringAgent": p.ringAgent, "dial": p.dial, "ring": p.ring, "transfer": p.transfer, "move": p.move,
		"hold": p.hold, "resume": p.resume, "record": p.record, "stopRecording": p.stopRecording,
	} {
		s.Handlers["Pbx/"+name] = h
	}
}

// Run keeps the connection to the event socket and turns its events into
// commands until ctx ends; a lost connection is made again.
func (p *pbx) Run(ctx context.Context) {
	for ctx.Err() == nil {
		c, err := dialESL(ctx, p.addr, p.pass, pbxEvents...)
		if err != nil {
			p.log.Warn("the PBX's event socket is not reachable", "addr", p.addr, "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
			continue
		}
		p.log.Info("connected to the PBX", "addr", p.addr)
		p.mu.Lock()
		p.esl = c
		p.mu.Unlock()
		go func() {
			<-ctx.Done()
			c.Close()
		}()
		for e := range c.Events() {
			p.event(e)
		}
		p.log.Warn("the PBX's event socket is lost", "err", c.Err())
	}
}

func (p *pbx) conn() (*esl, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.esl == nil {
		return nil, fmt.Errorf("not connected to the PBX")
	}
	select {
	case <-p.esl.Done():
		return nil, fmt.Errorf("not connected to the PBX")
	default:
	}
	return p.esl, nil
}

func (p *pbx) knows(uuid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.known[uuid]
}

func (p *pbx) know(uuid string) {
	p.mu.Lock()
	p.known[uuid] = true
	p.mu.Unlock()
}

// event turns a PBX event into a command on the channel.
func (p *pbx) event(e Event) {
	uuid := e.Get("Unique-ID")
	path := "/api/Telephony.Channel/" + url.PathEscape(uuid)
	switch e.Get("Event-Name") {
	case "CHANNEL_PARK":
		// A call to a line parks in the lines' context; nothing else is a
		// new call (the test phones park in theirs).
		if p.knows(uuid) || e.Get("Call-Direction") != "inbound" || e.Get("Caller-Context") != linesContext {
			return
		}
		p.know(uuid)
		args := map[string]any{"to": e.Get("Caller-Destination-Number")}
		if from := callerNumber(e); from != "" {
			args["from"] = from
		}
		p.send(&Reply{Path: path + "/Parked", Args: args})
	case "CHANNEL_ANSWER":
		if p.knows(uuid) {
			p.send(&Reply{Path: path + "/Answered"})
		}
	case "DTMF":
		if !p.knows(uuid) {
			return
		}
		args := map[string]any{"digit": e.Get("DTMF-Digit")}
		from := callerNumber(e)
		if e.Get("Call-Direction") == "outbound" {
			from = e.Get("Caller-Destination-Number")
		}
		if from != "" {
			args["from"] = from
		}
		p.send(&Reply{Path: path + "/Dtmf", Args: args})
	case "CUSTOM":
		if e.Get("Event-Subclass") != "conference::maintenance" || e.Get("Action") != "add-member" || !p.knows(uuid) {
			return
		}
		room, id := e.Get("Conference-Name"), e.Get("Member-ID")
		p.mu.Lock()
		p.members[uuid] = member{room: room, id: id}
		p.mu.Unlock()
		p.send(&Reply{Path: path + "/Joined", Args: map[string]any{"room": room, "memberId": id}})
	case "CHANNEL_HANGUP_COMPLETE":
		if !p.knows(uuid) {
			return
		}
		p.mu.Lock()
		delete(p.known, uuid)
		delete(p.members, uuid)
		p.mu.Unlock()
		p.send(&Reply{Path: path + "/HungUp", Args: map[string]any{"busy": e.Get("Hangup-Cause") == "USER_BUSY"}})
	}
}

// callerNumber is the caller's number, "" when it is hidden.
func callerNumber(e Event) string {
	n := e.Get("Caller-Caller-ID-Number")
	switch strings.ToLower(n) {
	case "", "anonymous", "hidden", "unknown", "0000000000":
		return ""
	}
	return n
}

// send delivers a command of the role pbx to the model, in order.
func (p *pbx) send(r *Reply) { p.svc.answer("Pbx", p.tenant, r) }

type channelReq struct {
	ChannelID string   `json:"channelId"`
	Prompts   []string `json:"prompts"`
	Music     bool     `json:"music"`
	// the conference to transfer or move the channel to
	Conference   string `json:"conference"`
	ToConference string `json:"toConference"`
}

func (p *pbx) api(cmd string) error {
	c, err := p.conn()
	if err != nil {
		return err
	}
	_, err = c.API(cmd)
	return err
}

func decode[T any](body []byte) (T, error) {
	var r T
	err := json.Unmarshal(body, &r)
	return r, err
}

// uuidRe is a channel's uuid: the commands take nothing else.
var uuidRe = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)

func (p *pbx) channel(body []byte) (channelReq, error) {
	r, err := decode[channelReq](body)
	if err == nil && !uuidRe.MatchString(r.ChannelID) {
		err = fmt.Errorf("not a channel: %q", r.ChannelID)
	}
	return r, err
}

func (p *pbx) answer(_ context.Context, body []byte) (*Reply, error) {
	r, err := p.channel(body)
	if err != nil {
		return nil, err
	}
	return nil, p.api("uuid_answer " + r.ChannelID)
}

// holdMusic is what a waiting caller hears without a music file: a soft
// tone every four seconds.
const holdMusic = "tone_stream://L=-1;%(300,3700,523,659)"

// play speaks the prompts, then the hold music.
func (p *pbx) play(_ context.Context, body []byte) (*Reply, error) {
	r, err := p.channel(body)
	if err != nil {
		return nil, err
	}
	c, err := p.conn()
	if err != nil {
		return nil, err
	}
	_, _ = c.API("uuid_break " + r.ChannelID + " all")
	for _, text := range r.Prompts {
		if err := c.Execute(r.ChannelID, "speak", "flite|kal|"+speakable(text)); err != nil {
			return nil, err
		}
	}
	if r.Music {
		return nil, c.Execute(r.ChannelID, "playback", holdMusic)
	}
	return nil, nil
}

// speakable is the text as flite's argument: no line breaks or pipes.
func speakable(s string) string {
	return strings.NewReplacer("\n", " ", "|", " ", "\r", " ").Replace(s)
}

func (p *pbx) stopPlaying(_ context.Context, body []byte) (*Reply, error) {
	r, err := p.channel(body)
	if err != nil {
		return nil, err
	}
	return nil, p.api("uuid_break " + r.ChannelID + " all")
}

func (p *pbx) hangup(_ context.Context, body []byte) (*Reply, error) {
	r, err := p.channel(body)
	if err != nil {
		return nil, err
	}
	if err := p.api("uuid_kill " + r.ChannelID); err != nil && !strings.Contains(err.Error(), "No such channel") {
		return nil, err
	}
	return nil, nil
}

func (p *pbx) park(_ context.Context, body []byte) (*Reply, error) {
	r, err := p.channel(body)
	if err != nil {
		return nil, err
	}
	return nil, p.api("uuid_park " + r.ChannelID)
}

// roomRe is a conference's name as the model makes it: agent-…, call-….
var roomRe = regexp.MustCompile(`^[0-9A-Za-z_.+-]{1,96}$`)

func (p *pbx) transfer(_ context.Context, body []byte) (*Reply, error) {
	r, err := p.channel(body)
	if err != nil {
		return nil, err
	}
	if !roomRe.MatchString(r.Conference) {
		return nil, fmt.Errorf("not a conference: %q", r.Conference)
	}
	return nil, p.api("uuid_transfer " + r.ChannelID + " conference:" + r.Conference + "@default inline")
}

// move takes a channel out of its conference into another one.
func (p *pbx) move(_ context.Context, body []byte) (*Reply, error) {
	r, err := p.channel(body)
	if err != nil {
		return nil, err
	}
	if !roomRe.MatchString(r.ToConference) {
		return nil, fmt.Errorf("not a conference: %q", r.ToConference)
	}
	return nil, p.api("uuid_transfer " + r.ChannelID + " conference:" + r.ToConference + "@default inline")
}

// hold: the member hears nothing and is not heard.
func (p *pbx) hold(_ context.Context, body []byte) (*Reply, error) {
	return nil, p.members2(body, "deaf", "mute")
}

func (p *pbx) resume(_ context.Context, body []byte) (*Reply, error) {
	return nil, p.members2(body, "undeaf", "unmute")
}

func (p *pbx) members2(body []byte, cmds ...string) error {
	r, err := p.channel(body)
	if err != nil {
		return err
	}
	p.mu.Lock()
	m, found := p.members[r.ChannelID]
	p.mu.Unlock()
	if !found {
		return fmt.Errorf("the channel %s is in no conference", r.ChannelID)
	}
	for _, c := range cmds {
		if err := p.api("conference " + m.room + " " + c + " " + m.id); err != nil {
			return err
		}
	}
	return nil
}

type dialReq struct {
	CallID     string  `json:"callId"`
	AgentID    string  `json:"agentId"`
	Phone      *string `json:"phone"`
	Extension  string  `json:"extension"`
	CallerID   string  `json:"callerId"`
	Conference string  `json:"conference"`
}

// numberRe is a phone number or an extension the PBX dials.
var numberRe = regexp.MustCompile(`^\+?[0-9]{2,15}$`)

// ringAgent rings the agent's softphone into the agent's conference.
func (p *pbx) ringAgent(ctx context.Context, body []byte) (*Reply, error) {
	r, err := decode[dialReq](body)
	if err != nil {
		return nil, err
	}
	if !numberRe.MatchString(r.Extension) || !roomRe.MatchString(r.Conference) {
		return nil, fmt.Errorf("not an extension or a conference: %q, %q", r.Extension, r.Conference)
	}
	failed := "/api/Telephony.Agent/" + url.PathEscape(r.AgentID) + "/SoftphoneFailed"
	return p.originate(ctx, fmt.Sprintf(p.agents, r.Extension), "", "&conference("+r.Conference+"@default)",
		map[string]any{"agentId": r.AgentID}, failed)
}

// dial calls a phone into a conference for a call.
func (p *pbx) dial(ctx context.Context, body []byte) (*Reply, error) {
	r, err := decode[dialReq](body)
	if err != nil {
		return nil, err
	}
	if !roomRe.MatchString(r.Conference) {
		return nil, fmt.Errorf("not a conference: %q", r.Conference)
	}
	failed := "/api/Telephony.Call/" + url.PathEscape(r.CallID) + "/DialFailed"
	if r.Phone == nil || !numberRe.MatchString(*r.Phone) {
		return &Reply{Path: failed, Args: map[string]string{"cause": "INVALID_NUMBER_FORMAT"}}, nil
	}
	return p.originate(ctx, fmt.Sprintf(p.phones, *r.Phone), r.CallerID, "&conference("+r.Conference+"@default)",
		map[string]any{"callId": r.CallID}, failed)
}

// ring calls a phone and parks it when answered, for a call the apps ask
// for.
func (p *pbx) ring(ctx context.Context, body []byte) (*Reply, error) {
	r, err := decode[dialReq](body)
	if err != nil {
		return nil, err
	}
	failed := "/api/Telephony.Call/" + url.PathEscape(r.CallID) + "/DialFailed"
	if r.Phone == nil || !numberRe.MatchString(*r.Phone) {
		return &Reply{Path: failed, Args: map[string]string{"cause": "INVALID_NUMBER_FORMAT"}}, nil
	}
	return p.originate(ctx, fmt.Sprintf(p.phones, *r.Phone), r.CallerID, "&park()",
		map[string]any{"callId": r.CallID}, failed)
}

// originate opens a channel: the model learns whose it is first, then the
// PBX dials; a dial the PBX cannot make is answered at failed.
func (p *pbx) originate(ctx context.Context, dest, callerID, then string, owner map[string]any, failed string) (*Reply, error) {
	c, err := p.conn()
	if err != nil {
		return nil, err
	}
	uuid := newUUID()
	p.know(uuid)
	p.send(&Reply{Path: "/api/Telephony.Channel/" + uuid + "/Originated", Args: owner})
	vars := "origination_uuid=" + uuid + ",ignore_early_media=true,originate_timeout=60"
	if callerID != "" && numberRe.MatchString(callerID) {
		vars += ",origination_caller_id_number=" + callerID + ",origination_caller_id_name=Fareline"
	}
	wait, cancel := context.WithTimeout(ctx, 70*time.Second)
	defer cancel()
	if _, err := c.BgAPI(wait, "originate {"+vars+"}"+dest+" "+then); err != nil {
		cause := strings.TrimSpace(err.Error())
		if cause == "" || strings.Contains(cause, "context") {
			cause = "NO_ANSWER"
		}
		return &Reply{Path: failed, Args: map[string]string{"cause": cause}}, nil
	}
	return nil, nil
}

type recordReq struct {
	RecordingID string `json:"recordingId"`
	Conference  string `json:"conference"`
}

// fileRe is what of a recording's id makes its file name.
var fileRe = regexp.MustCompile(`[^0-9A-Za-z_.@+-]`)

// record starts recording the conference.
func (p *pbx) record(_ context.Context, body []byte) (*Reply, error) {
	r, err := decode[recordReq](body)
	if err != nil {
		return nil, err
	}
	if !roomRe.MatchString(r.Conference) {
		return nil, fmt.Errorf("not a conference: %q", r.Conference)
	}
	name := fileRe.ReplaceAllString(r.RecordingID, "_") + ".wav"
	p.mu.Lock()
	p.files[r.RecordingID] = name
	p.mu.Unlock()
	return nil, p.api("conference " + r.Conference + " recording start " + p.records + "/" + name)
}

// stopRecording stops it, uploads the file to the engine and reports it.
func (p *pbx) stopRecording(ctx context.Context, body []byte) (*Reply, error) {
	r, err := decode[recordReq](body)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	name, found := p.files[r.RecordingID]
	delete(p.files, r.RecordingID)
	p.mu.Unlock()
	if !found {
		name = fileRe.ReplaceAllString(r.RecordingID, "_") + ".wav"
	}
	if roomRe.MatchString(r.Conference) {
		// The conference may be gone with its last member: the recording
		// stopped with it.
		_ = p.api("conference " + r.Conference + " recording stop " + p.records + "/" + name)
	}
	if p.local == "" {
		return nil, nil
	}
	local := filepath.Join(p.local, name)
	var data []byte
	for i := 0; i < 20; i++ { // FreeSWITCH closes the file a moment after
		if data, err = os.ReadFile(local); err == nil && len(data) > 44 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err != nil {
		return nil, fmt.Errorf("the recording %s: %w", local, err)
	}
	file, err := p.upload(ctx, name, data)
	if err != nil {
		return nil, err
	}
	_ = os.Remove(local)
	return &Reply{Path: "/api/Telephony.Recording/" + url.PathEscape(r.RecordingID) + "/Saved",
		Args: map[string]any{"recordedAudio": file}}, nil
}

// upload puts a file to the engine's files as the role pbx and gives the
// file the engine made of it.
func (p *pbx) upload(ctx context.Context, name string, data []byte) (json.RawMessage, error) {
	s := p.svc
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(s.Engine, "/")+"/api/files?name="+url.QueryEscape(name), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "audio/wav")
	s.authorize(req, "Pbx", p.tenant)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("the engine did not take the recording: %d %s", resp.StatusCode, out)
	}
	return out, nil
}

// newUUID is a random uuid for a channel the service opens.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
