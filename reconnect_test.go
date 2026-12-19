package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sharkbite/internal/vpnprov"
)

func TestRetryDelay(t *testing.T) {
	for i, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		if got := retryDelay(i); got != want {
			t.Errorf("after %d tries: %v, want %v", i, got, want)
		}
	}
	if got := retryDelay(1000); got != 10*time.Minute {
		t.Errorf("after 1000 tries: %v", got)
	}
}

// A lost VPN is tried again until it's back, however long the network is
// down; nothing else is.
func TestRetryLost(t *testing.T) {
	failed := VpnStatus{State: "error", Error: "VPN not passing traffic"}
	synctest.Test(t, func(t *testing.T) {
		a := &App{vpn: failed, lost: lostVpn{lost: true}}
		tries := 0
		var again func()
		again = func() {
			tries++
			a.mu.Lock()
			a.vpn = failed
			if tries == 8 { // the network is back
				a.vpn = VpnStatus{State: "connected"}
			}
			a.mu.Unlock()
			a.retryLost(again)
		}
		a.retryLost(again)
		if msg := a.GetVpnStatus().Error; !strings.Contains(msg, "trying again at") {
			t.Errorf("not shown: %q", msg)
		}
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if tries != 8 {
			t.Errorf("%d tries, want 8 (until connected, then none)", tries)
		}
		if a.lost != (lostVpn{}) {
			t.Errorf("after connecting: %+v", a.lost)
		}
	})

	for name, c := range map[string]struct {
		app    *App
		before func(*App) // once it's been scheduled
	}{
		"never connected": {app: &App{vpn: failed}},
		"refused sign-in": {app: &App{vpn: failed, lost: lostVpn{lost: true, hold: true}}},
		"quitting":        {app: &App{vpn: failed, lost: lostVpn{lost: true}, shuttingDown: true}},
		"quit meanwhile":  {&App{vpn: failed, lost: lostVpn{lost: true}}, func(a *App) { a.shuttingDown = true }},
		"connecting":      {&App{vpn: failed, lost: lostVpn{lost: true}}, func(a *App) { a.vpn.State = "connecting" }},
		"other settings":  {&App{vpn: failed, lost: lostVpn{lost: true}}, func(a *App) { a.lost.lost = false }},
	} {
		synctest.Test(t, func(t *testing.T) {
			tried := false
			c.app.retryLost(func() { tried = true })
			if c.before != nil {
				c.app.mu.Lock()
				c.before(c.app)
				c.app.mu.Unlock()
			}
			time.Sleep(time.Hour)
			synctest.Wait()
			if tried {
				t.Errorf("%s: tried again", name)
			}
		})
	}
}

func TestNoteFailure(t *testing.T) {
	a := &App{}
	for _, c := range []struct {
		err  error
		hold bool
	}{
		{vpnprov.SignInError("PIA: wrong username or password"), true},
		{fmt.Errorf("x: %w", vpnprov.SignInError("y")), true},
		{&rateLimitError{"PIA", time.Now()}, true}, // has its own timer
		{errors.New("couldn't reach PIA: no route to host"), false},
	} {
		if a.noteFailure(c.err); a.lost.hold != c.hold {
			t.Errorf("%v: hold %v, want %v", c.err, a.lost.hold, c.hold)
		}
	}
}

// One new WARP device for each lost connection, however many tries it takes.
func TestMayRegisterWarp(t *testing.T) {
	a := &App{}
	if !a.mayRegisterWarp() {
		t.Error("not when connecting normally")
	}
	a.lost.lost = true
	if !a.mayRegisterWarp() {
		t.Error("not the first time after losing it")
	}
	a.lost.registered = true
	if a.mayRegisterWarp() {
		t.Error("registered again on a later try")
	}
}
