package main

// A client of FreeSWITCH's event socket (inbound mode): the service
// connects to the PBX, authenticates, subscribes to the events it turns
// into the model's commands, and sends commands — api, bgapi, sendmsg. One
// reader goroutine takes every message: a command's reply goes to the
// caller waiting for it (replies come in the order of the commands), a
// background job's result to the bgapi call, an event to the events
// channel in order.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Event is a PBX event: its headers, the values unescaped.
type Event map[string]string

// Get is a header of the event, "" without it.
func (e Event) Get(name string) string { return e[name] }

// esl is a connection to the event socket.
type esl struct {
	conn   net.Conn
	events chan Event

	wmu     sync.Mutex // one command written and its reply awaited at a time in order
	replies chan reply

	jmu  sync.Mutex
	jobs map[string]chan string // Job-UUID → the background job's result

	done chan struct{}
	err  error
}

type reply struct {
	headers textproto.MIMEHeader
	body    string
}

// dialESL connects to the event socket at addr, authenticates with the
// password and subscribes to the events.
func dialESL(ctx context.Context, addr, password string, events ...string) (*esl, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	c := &esl{
		conn:    conn,
		events:  make(chan Event, 1024),
		replies: make(chan reply, 1),
		jobs:    map[string]chan string{},
		done:    make(chan struct{}),
	}
	r := textproto.NewReader(bufio.NewReader(conn))
	h, _, err := readMessage(r)
	if err != nil || h.Get("Content-Type") != "auth/request" {
		conn.Close()
		return nil, fmt.Errorf("the event socket did not ask to authenticate: %v", err)
	}
	go c.read(r)
	if rep, err := c.send("auth " + password); err != nil || !ok(rep) {
		c.Close()
		return nil, fmt.Errorf("the event socket refused the password: %s %v", rep.headers.Get("Reply-Text"), err)
	}
	if rep, err := c.send("event plain " + strings.Join(append(events, "BACKGROUND_JOB"), " ")); err != nil || !ok(rep) {
		c.Close()
		return nil, fmt.Errorf("the event socket refused the events: %s %v", rep.headers.Get("Reply-Text"), err)
	}
	return c, nil
}

// Close closes the connection; the events channel closes after it.
func (c *esl) Close() error { return c.conn.Close() }

// Done is closed when the connection is lost; Err tells why.
func (c *esl) Done() <-chan struct{} { return c.done }

func (c *esl) Err() error { return c.err }

// Events are the PBX's events in their order.
func (c *esl) Events() <-chan Event { return c.events }

// API runs an api command and gives its body: "+OK …" or "-ERR …".
func (c *esl) API(cmd string) (string, error) {
	rep, err := c.send("api " + cmd)
	if err != nil {
		return "", err
	}
	body := strings.TrimSpace(rep.body)
	if strings.HasPrefix(body, "-ERR") {
		return body, errors.New(body)
	}
	return body, nil
}

// BgAPI runs a background command and waits for its result, as long as
// ctx lets it: "+OK …" or an error with FreeSWITCH's "-ERR cause".
func (c *esl) BgAPI(ctx context.Context, cmd string) (string, error) {
	rep, err := c.send("bgapi " + cmd)
	if err != nil {
		return "", err
	}
	job := rep.headers.Get("Job-Uuid")
	if job == "" {
		return "", fmt.Errorf("bgapi: %s", rep.headers.Get("Reply-Text"))
	}
	ch := c.job(job)
	select {
	case res := <-ch:
		res = strings.TrimSpace(res)
		if strings.HasPrefix(res, "-ERR") {
			return res, errors.New(strings.TrimSpace(strings.TrimPrefix(res, "-ERR")))
		}
		return res, nil
	case <-ctx.Done():
		c.jmu.Lock()
		delete(c.jobs, job)
		c.jmu.Unlock()
		return "", ctx.Err()
	case <-c.done:
		return "", c.err
	}
}

// Execute runs a dialplan application on a channel (sendmsg): the PBX
// queues it after what the channel runs now, so prompts play in order.
func (c *esl) Execute(uuid, app, arg string) error {
	rep, err := c.send("sendmsg " + uuid + "\ncall-command: execute\nexecute-app-name: " + app +
		"\nexecute-app-arg: " + arg + "\nevent-lock: true")
	if err != nil {
		return err
	}
	if !ok(rep) {
		return fmt.Errorf("sendmsg %s %s: %s", uuid, app, rep.headers.Get("Reply-Text"))
	}
	return nil
}

func (c *esl) job(id string) chan string {
	c.jmu.Lock()
	defer c.jmu.Unlock()
	ch, found := c.jobs[id]
	if !found {
		ch = make(chan string, 1)
		c.jobs[id] = ch
	}
	return ch
}

// send writes a command and waits for its reply.
func (c *esl) send(cmd string) (reply, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c.conn, cmd+"\n\n"); err != nil {
		return reply{}, err
	}
	select {
	case rep := <-c.replies:
		return rep, nil
	case <-time.After(10 * time.Second):
		return reply{}, fmt.Errorf("the event socket did not reply to %q", strings.SplitN(cmd, "\n", 2)[0])
	case <-c.done:
		return reply{}, c.err
	}
}

func (c *esl) read(r *textproto.Reader) {
	defer close(c.events)
	defer close(c.done)
	for {
		h, body, err := readMessage(r)
		if err != nil {
			c.err = fmt.Errorf("the event socket is lost: %w", err)
			return
		}
		switch h.Get("Content-Type") {
		case "command/reply", "api/response":
			c.replies <- reply{headers: h, body: body}
		case "text/event-plain":
			e := parseEvent(body)
			if e.Get("Event-Name") == "BACKGROUND_JOB" {
				c.job(e.Get("Job-UUID")) <- e.Get("_body")
				continue
			}
			c.events <- e
		case "text/disconnect-notice":
			c.err = errors.New("the event socket disconnected")
			return
		}
	}
}

// readMessage reads one message: headers, then Content-Length bytes.
func readMessage(r *textproto.Reader) (textproto.MIMEHeader, string, error) {
	h, err := r.ReadMIMEHeader()
	if err != nil {
		return nil, "", err
	}
	n, _ := strconv.Atoi(h.Get("Content-Length"))
	if n == 0 {
		return h, "", nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r.R, buf); err != nil {
		return nil, "", err
	}
	return h, string(buf), nil
}

// parseEvent reads a plain event: "Name: url-escaped value" lines, then
// an optional body after an empty line (a background job's result).
func parseEvent(s string) Event {
	e := Event{}
	head, body, _ := strings.Cut(s, "\n\n")
	for _, line := range strings.Split(head, "\n") {
		k, v, found := strings.Cut(line, ": ")
		if !found {
			continue
		}
		if u, err := url.QueryUnescape(v); err == nil {
			v = u
		}
		e[k] = v
	}
	if body != "" {
		e["_body"] = body
	}
	return e
}

func ok(r reply) bool { return strings.HasPrefix(r.headers.Get("Reply-Text"), "+OK") }
