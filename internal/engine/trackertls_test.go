package engine

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	trHttp "github.com/anacrolix/torrent/tracker/http"
)

// A client configured like the library's tracker client: certificate checks
// off, dialing through our hook.
func libraryClient() *http.Client {
	var d net.Dialer
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext:     verifiedTrackerDial(d.DialContext),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "example.com"},
	}}
}

func TestTrackerTLSVerified(t *testing.T) {
	ok := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "announce ok")
	}))
	defer ok.Close()
	pool := x509.NewCertPool()
	pool.AddCert(ok.Certificate())
	trackerRoots = pool
	t.Cleanup(func() { trackerRoots = nil })

	// A trusted tracker works through the bridge.
	resp, err := libraryClient().Get(ok.URL + "/announce?passkey=x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "announce ok" {
		t.Fatalf("got %q", body)
	}

	// One whose certificate isn't trusted never receives the request.
	var reached bool
	bad := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true }))
	// The client is meant to reject this certificate; don't log the handshake.
	bad.Config.ErrorLog = log.New(io.Discard, "", 0)
	other, err := bridgeCert() // any certificate the pool doesn't trust
	if err != nil {
		t.Fatal(err)
	}
	bad.TLS = &tls.Config{Certificates: []tls.Certificate{other}}
	bad.StartTLS()
	defer bad.Close()
	if _, err := libraryClient().Get(bad.URL + "/announce?passkey=x"); err == nil || reached {
		t.Fatalf("untrusted tracker: err %v, reached %v", err, reached)
	}

	// Plain HTTP passes straight through.
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "plain") }))
	defer plain.Close()
	resp, err = libraryClient().Get(plain.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "plain" {
		t.Fatalf("plain: %q", body)
	}
}

// Through the library's own HTTPS tracker client, set up as the engine sets
// it up (useVerifiedTrackers): a trusted tracker answers, an untrusted one
// isn't reached. Since torrent v1.64.0 the library checks certificates
// itself and rejects the bridge's throwaway one, so with its default every
// HTTPS tracker failed; the imitation client above couldn't show that.
func TestTrackerTLSThroughLibrary(t *testing.T) {
	ok := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "d8:intervali1800e5:peers0:e")
	}))
	defer ok.Close()
	pool := x509.NewCertPool()
	pool.AddCert(ok.Certificate())
	trackerRoots = pool
	t.Cleanup(func() { trackerRoots = nil })

	announce := func(t *testing.T, cfg *torrent.ClientConfig, rawURL string) error {
		t.Helper()
		u, err := url.Parse(rawURL + "/announce")
		if err != nil {
			t.Fatal(err)
		}
		cl := trHttp.NewClient(u, trHttp.NewClientOpts{
			DialContext:        cfg.TrackerDialContext,
			ServerName:         u.Hostname(),
			InsecureSkipVerify: cfg.TrackerInsecureSkipVerify,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err = cl.Announce(ctx, trHttp.AnnounceRequest{}, trHttp.AnnounceOpt{})
		return err
	}
	var d net.Dialer
	cfg := torrent.NewDefaultClientConfig()
	cfg.HTTPProxy = http.ProxyFromEnvironment
	useVerifiedTrackers(cfg, d.DialContext)
	if cfg.HTTPProxy != nil {
		t.Error("trackers could be reached through a proxy from the environment")
	}
	if err := announce(t, cfg, ok.URL); err != nil {
		t.Fatalf("trusted tracker: %v", err)
	}

	// Without turning the library's own check off, the bridge's certificate
	// is refused: the failure this guards against.
	strict := torrent.NewDefaultClientConfig()
	strict.TrackerDialContext = verifiedTrackerDial(d.DialContext)
	if announce(t, strict, ok.URL) == nil {
		t.Error("the library accepted the bridge's certificate with its own check on (test no longer shows the problem)")
	}

	var reached bool
	bad := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true }))
	bad.Config.ErrorLog = log.New(io.Discard, "", 0)
	other, err := bridgeCert()
	if err != nil {
		t.Fatal(err)
	}
	bad.TLS = &tls.Config{Certificates: []tls.Certificate{other}}
	bad.StartTLS()
	defer bad.Close()
	if err := announce(t, cfg, bad.URL); err == nil || reached {
		t.Fatalf("untrusted tracker: err %v, reached %v", err, reached)
	}
}
