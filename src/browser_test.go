package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mxschmitt/playwright-go"
)

// TestBrowserAgent: an incoming call reaches an agent in a browser. The
// office runs on the web build of pilot-ui (PILOT_UI, its web/dist) with
// the Softphone; Chromium (reasonrd web install) has a fake microphone.
// The softphone registers with FreeSWITCH over SIP on a WebSocket, the
// shift starts — the PBX rings it, it answers into the agent's conference
// over WebRTC — a phone calls the line, the agent answers on the desk and
// talks, the caller hangs up.
func TestBrowserAgent(t *testing.T) {
	ui := os.Getenv("PILOT_UI")
	if ui == "" {
		t.Skip("PILOT_UI: the web build of pilot-ui (web/dist)")
	}
	if _, err := os.Stat(filepath.Join(ui, "index.html")); err != nil {
		t.Skipf("PILOT_UI: no web build in %s", ui)
	}
	c := newCallCenter(t, ui, "[media_webrtc=true]user/%s@fareline.local")
	pw, err := playwright.Run(&playwright.RunOptions{Verbose: false})
	if err != nil {
		t.Skipf("no Playwright (reasonrd web install): %v", err)
	}
	t.Cleanup(func() { _ = pw.Stop() })
	browser, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{
		Args: []string{"--use-fake-ui-for-media-stream", "--use-fake-device-for-media-stream"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = browser.Close() })
	ctx, err := browser.NewContext(playwright.BrowserNewContextOptions{Permissions: []string{"microphone"}})
	if err != nil {
		t.Fatal(err)
	}
	page, err := ctx.NewPage()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := page.Goto(c.engine + "/ui/Office/"); err != nil {
		t.Fatal(err)
	}
	session := `{"authorization":"` + c.agent + `","me":"` + c.ann + `","label":"Ann Baker"}`
	if _, err := page.Evaluate(`s => sessionStorage.setItem("reasonr.session", s)`, session); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Goto(c.engine + "/ui/Office/Telephony.AgentDesk"); err != nil {
		t.Fatal(err)
	}
	see := func(text, what string) {
		t.Helper()
		if err := page.GetByText(text, playwright.PageGetByTextOptions{Exact: playwright.Bool(true)}).First().
			WaitFor(playwright.LocatorWaitForOptions{Timeout: playwright.Float(20000)}); err != nil {
			t.Fatalf("%s: no %q on the desk", what, text)
		}
	}
	click := func(label string) {
		t.Helper()
		if err := page.GetByRole("button", playwright.PageGetByRoleOptions{Name: label, Exact: playwright.Bool(true)}).Click(); err != nil {
			t.Fatalf("the button %q: %v", label, err)
		}
	}
	see("Softphone ready", "the softphone registers with the PBX")
	click("Start the shift")
	see("Softphone in the conference", "the PBX rings the softphone into the agent's conference")
	waitFor(t, c.desk("away"), "the shift starts")
	click("Take calls")
	waitFor(t, c.desk("available"), "the agent takes calls")
	caller := c.dialIn("+15125550177")
	waitFor(t, c.desk("ringing"), "the agent's phone rings")
	see("+15125550177", "the desk shows who calls")
	click("Answer")
	waitFor(t, c.desk("talking"), "the caller joins the agent's conference")
	if _, err := c.phones.API("uuid_kill " + caller); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c.desk("available"), "the caller hangs up: the agent takes calls again")
	see("Softphone in the conference", "the softphone stays in the agent's conference")
}
