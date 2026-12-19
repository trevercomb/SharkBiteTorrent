package main

import (
	"errors"
	"fmt"
	"time"

	"sharkbite/internal/vpnprov"
)

// Getting a lost VPN back. When a connection that worked stops working (the
// Wi-Fi was off for a few minutes), the monitor reconnects; if that fails
// too, because the network is still down, the app keeps trying, less and less
// often, until it's back. Only for a connection that was lost: one that never
// worked (a wrong setting) waits for the user.

// lostVpn is the state of that. Guarded by App.mu.
type lostVpn struct {
	lost  bool // a working connection was lost, and none has worked since
	hold  bool // the last error isn't one that trying again can fix
	tries int
	timer *time.Timer
	// registered: a new WARP device was registered since the connection was
	// lost (or the user last asked to reconnect). Trying again every few
	// minutes mustn't register one each time.
	registered bool
}

// retryDelay is how long to wait before trying again after tries attempts:
// 30 s, 1, 2, 4 and 8 minutes, then every 10.
func retryDelay(tries int) time.Duration {
	return min(30*time.Second<<min(tries, 5), 10*time.Minute)
}

func (l *lostVpn) stopTimer() {
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
}

// reconnectLost reconnects a connection that stopped working.
func (a *App) reconnectLost() {
	a.mu.Lock()
	a.lost.lost = true
	a.mu.Unlock()
	a.reconnect()
}

// Reconnect is the user asking for it: trying again starts over. With a
// connection up (they saw it stop working before the monitor was sure), that
// one counts as lost.
func (a *App) Reconnect() {
	a.mu.Lock()
	a.lost.lost = a.lost.lost || a.tun != nil
	a.lost.stopTimer()
	a.lost.tries, a.lost.registered = 0, false
	a.mu.Unlock()
	a.reconnect()
}

// reconnectChanged connects with new VPN settings. Whatever was lost was
// another connection.
func (a *App) reconnectChanged() {
	a.mu.Lock()
	a.lost.stopTimer()
	a.lost = lostVpn{}
	a.mu.Unlock()
	a.reconnect()
}

// retryLost is called after each attempt to reconnect: if it failed and the
// connection had been lost, again is called after a while.
func (a *App) retryLost(again func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lost.stopTimer()
	if a.vpn.State != "error" {
		a.lost = lostVpn{} // connected
		return
	}
	if !a.lost.lost || a.lost.hold || a.shuttingDown {
		return
	}
	wait := retryDelay(a.lost.tries)
	a.lost.tries++
	a.vpn.Error += fmt.Sprintf(" (trying again at %s)", time.Now().Add(wait).Format("15:04:05"))
	a.lost.timer = time.AfterFunc(wait, func() {
		a.mu.Lock()
		retry := a.lost.lost && a.vpn.State == "error" && !a.shuttingDown
		a.mu.Unlock()
		if retry {
			again()
		}
	})
}

// noteFailure remembers whether trying again by itself makes sense after
// err. Not if the provider refused the sign-in (repeating that can lock the
// account) or there's nothing to connect with; and where the provider asked
// the app to wait, noteRateLimit tries again when that's over.
func (a *App) noteFailure(err error) {
	var refused vpnprov.SignInError
	var limited *rateLimitError
	a.mu.Lock()
	a.lost.hold = errors.As(err, &refused) || errors.As(err, &limited)
	a.mu.Unlock()
}

// mayRegisterWarp reports whether a new WARP device may be registered
// because the saved one doesn't work.
func (a *App) mayRegisterWarp() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.lost.lost || !a.lost.registered
}
