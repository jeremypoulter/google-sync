// Package fakegoogle pairs fake Gmail and Drive servers for an old and a
// new account, and gives client options that route real API URLs to them,
// so code that builds its own gmail and drive services can be tested.
package fakegoogle

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"

	"github.com/jeremypoulter/google-sync/internal/fakedrive"
	"github.com/jeremypoulter/google-sync/internal/fakegmail"
)

// World is an old and a new account.
type World struct {
	SrcMail, DstMail   *fakegmail.Server
	SrcDrive, DstDrive *fakedrive.Server
	// Src and Dst are client options for the old and new account.
	Src, Dst option.ClientOption
}

// OldEmail and NewEmail are the two accounts' addresses.
const (
	OldEmail = "old@family.example"
	NewEmail = "new@gmail.example"
)

// New starts the four fake servers. Storage defaults to plenty of room.
func New(t testing.TB) *World {
	t.Helper()
	w := &World{}
	w.SrcMail, _ = fakegmail.New(t)
	w.DstMail, _ = fakegmail.New(t)
	w.SrcMail.Email, w.DstMail.Email = OldEmail, NewEmail
	w.SrcDrive, _ = fakedrive.New(t, OldEmail, "s")
	w.DstDrive, _ = fakedrive.New(t, NewEmail, "d")
	w.DstDrive.Source = w.SrcDrive
	w.SrcDrive.SetQuota(fakedrive.Quota{Usage: 3e9, UsageInDrive: 1e9})
	w.DstDrive.SetQuota(fakedrive.Quota{Limit: 15e9, Usage: 1e9})
	w.Src = client(serve(t, w.SrcMail), serve(t, w.SrcDrive))
	w.Dst = client(serve(t, w.DstMail), serve(t, w.DstDrive))
	return w
}

func client(gmailURL, driveURL *url.URL) option.ClientOption {
	return option.WithHTTPClient(&http.Client{Transport: route{gmail: gmailURL, drive: driveURL}})
}

// route sends Gmail calls to one server and Drive calls (with /drive/v3
// removed) to the other.
type route struct{ gmail, drive *url.URL }

func (r route) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	target := r.drive
	if strings.Contains(req.URL.Path, "/gmail/") {
		target = r.gmail
	} else {
		req.URL.Path = strings.Replace(req.URL.Path, "/drive/v3", "", 1)
	}
	req.URL.Scheme, req.URL.Host, req.Host = target.Scheme, target.Host, target.Host
	return http.DefaultTransport.RoundTrip(req)
}

func serve(t testing.TB, h http.Handler) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return &url.URL{Scheme: "http", Host: ln.Addr().String()}
}
