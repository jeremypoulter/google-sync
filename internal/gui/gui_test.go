package gui

import (
	"context"
	"errors"
	"net/http"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/option"

	"github.com/jeremypoulter/google-sync/internal/app"
	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/fakedrive"
	"github.com/jeremypoulter/google-sync/internal/fakegmail"
	"github.com/jeremypoulter/google-sync/internal/fakegoogle"
	"github.com/jeremypoulter/google-sync/internal/profile"
)

type recorder struct {
	mu     sync.Mutex
	events map[string][]any
	done   chan RunResult
}

func (r *recorder) Emit(event string, data any) {
	r.mu.Lock()
	r.events[event] = append(r.events[event], data)
	r.mu.Unlock()
	if event == "done" {
		r.done <- data.(RunResult)
	}
}

func (r *recorder) count(event string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events[event])
}

func setup(t *testing.T) (*App, *recorder, *fakegoogle.World, *[]string) {
	t.Helper()
	g := fakegoogle.New(t)
	p, err := profile.Open(t.TempDir(), "kid1")
	if err != nil {
		t.Fatal(err)
	}
	p.Accounts[config.RoleOld] = &profile.Account{Email: fakegoogle.OldEmail}
	p.Accounts[config.RoleNew] = &profile.Account{Email: fakegoogle.NewEmail}
	sess := app.WithClients(p, func(context.Context) (option.ClientOption, option.ClientOption, error) {
		return g.Src, g.Dst, nil
	})
	rec := &recorder{events: map[string][]any{}, done: make(chan RunResult, 1)}
	var opened []string
	a := New(sess, rec, func(u string) error { opened = append(opened, u); return nil })
	return a, rec, g, &opened
}

func wait(t *testing.T, rec *recorder) RunResult {
	t.Helper()
	select {
	case r := <-rec.done:
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("run did not finish")
	}
	return RunResult{}
}

func TestRunBothServicesAndReport(t *testing.T) {
	a, rec, g, opened := setup(t)
	g.SrcMail.Add(fakegmail.Raw("a@example", "a"), "INBOX")
	g.SrcDrive.AddFile(&fakedrive.File{Name: "x.txt", Content: "x"})

	in, err := a.Info()
	if err != nil || in.OldEmail != fakegoogle.OldEmail || in.Gmail != nil || in.LabelPrefix != nil {
		t.Fatalf("info %+v %v", in, err)
	}
	if err := a.Start(Options{Gmail: true, Drive: true, LabelPrefix: "Old/"}); err != nil {
		t.Fatal(err)
	}
	res := wait(t, rec)
	if len(res.Results) != 2 || res.Results[0].Error != "" || res.Results[1].Error != "" {
		t.Fatalf("%+v", res)
	}
	if !strings.Contains(res.Results[0].Summary, "1 copied") || !strings.Contains(res.Results[1].Summary, "1 files copied") {
		t.Fatalf("%+v", res)
	}
	if rec.count("progress") == 0 || rec.count("log") == 0 {
		t.Error("no progress or log events")
	}
	in, _ = a.Info()
	if in.Gmail == nil || in.Drive == nil || in.LabelPrefix == nil || *in.LabelPrefix != "Old/" || in.Running {
		t.Fatalf("info after %+v", in)
	}
	if err := a.OpenReport(res.Results[0].Report); err != nil || len(*opened) != 1 {
		t.Fatalf("open report: %v %v", err, *opened)
	}
}

func TestOpenReportRefusesOtherFiles(t *testing.T) {
	a, _, _, opened := setup(t)
	dir := a.sess.Profile.Dir
	for _, p := range []string{
		"https://evil.example/x.csv",
		filepath.Join(dir, "profile.json"),
		filepath.Join(dir, "reports", "..", "..", "other", "x.csv"),
		filepath.Join(dir, "reports", "x.exe"),
	} {
		if err := a.OpenReport(p); err == nil {
			t.Errorf("opened %s", p)
		}
	}
	if len(*opened) != 0 {
		t.Fatal(*opened)
	}
}

func TestStartRefusesNothingAndDoubleStart(t *testing.T) {
	a, rec, g, _ := setup(t)
	if err := a.Start(Options{}); err == nil {
		t.Fatal("started with nothing chosen")
	}
	for i := range 50 {
		g.SrcMail.Add(fakegmail.Raw("m"+string(rune('a'+i%26))+string(rune('a'+i/26))+"@x", "m"), "INBOX")
	}
	if err := a.Start(Options{Gmail: true}); err != nil {
		t.Fatal(err)
	}
	if err := a.Start(Options{Gmail: true}); err == nil {
		t.Error("second start accepted while running")
	}
	a.Stop()
	res := wait(t, rec)
	if len(res.Results) != 1 || !res.Results[0].Stopped {
		t.Fatalf("%+v", res)
	}
	g.SrcMail.Settle(t)
	g.DstMail.Settle(t)
}

func TestSpaceCheck(t *testing.T) {
	a, _, g, _ := setup(t)
	g.SrcDrive.SetQuota(fakedrive.Quota{Usage: 20e9, UsageInDrive: 18e9})
	sp, err := a.CheckSpace()
	if err != nil {
		t.Fatal(err)
	}
	if sp.FitsDrive || sp.NewFree != "14.0 GB" || !strings.Contains(sp.Verdict, "Drive alone will NOT fit") {
		t.Fatalf("%+v", sp)
	}
	// Pooled Workspace storage: a huge Gmail figure is only a "might not".
	g.SrcDrive.SetQuota(fakedrive.Quota{Usage: 100e9, UsageInDrive: 1e9})
	sp, err = a.CheckSpace()
	if err != nil || !sp.FitsDrive || !strings.Contains(sp.Verdict, "Gmail might not") {
		t.Fatalf("%+v %v", sp, err)
	}
}

func TestTooBigDriveSaysWhatToTick(t *testing.T) {
	a, rec, g, _ := setup(t)
	g.SrcDrive.SetQuota(fakedrive.Quota{Usage: 20e9, UsageInDrive: 18e9})
	g.SrcDrive.AddFile(&fakedrive.File{Name: "x.txt", Content: "x"})
	if err := a.Start(Options{Drive: true}); err != nil {
		t.Fatal(err)
	}
	res := wait(t, rec)
	if len(res.Results) != 1 || !strings.Contains(res.Results[0].Error, "Start even if it looks too big") {
		t.Fatalf("%+v", res)
	}
	if err := a.Start(Options{Drive: true, SkipSpaceCheck: true}); err != nil {
		t.Fatal(err)
	}
	res = wait(t, rec)
	if res.Results[0].Error != "" || !strings.Contains(res.Results[0].Summary, "1 files copied") {
		t.Fatalf("%+v", res)
	}
}

func TestAssetsHaveThePage(t *testing.T) {
	for _, f := range []string{"index.html", "app.js", "style.css", "logo.svg"} {
		if _, err := fs.Stat(Assets(), f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestShutdownWaitsForTheRun(t *testing.T) {
	a, rec, g, _ := setup(t)
	for i := range 50 {
		g.SrcMail.Add(fakegmail.Raw("m"+string(rune('a'+i%26))+string(rune('a'+i/26))+"@x", "m"), "INBOX")
	}
	if err := a.Start(Options{Gmail: true}); err != nil {
		t.Fatal(err)
	}
	a.Shutdown(context.Background())
	// The run has ended (its result was sent) by the time Shutdown returns.
	select {
	case res := <-rec.done:
		if len(res.Results) != 1 {
			t.Fatalf("%+v", res)
		}
	default:
		t.Fatal("Shutdown returned before the run ended")
	}
	if in, _ := a.Info(); in.Running {
		t.Fatal("still running")
	}
	g.SrcMail.Settle(t)
	g.DstMail.Settle(t)
}

func TestSignInShowsTheAddressIfTheBrowserFails(t *testing.T) {
	t.Setenv("GMIGRATE_CLIENT_ID", "test-client")
	t.Setenv("GMIGRATE_CLIENT_SECRET", "test-secret")
	a, rec, _, _ := setup(t)
	a.openBrowser = func(string) error { return errors.New("no browser") }
	errc := make(chan error, 1)
	go func() {
		_, err := a.SignIn("old")
		errc <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for rec.count("signinurl") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no signinurl event")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// While the sign-in waits, a sync cannot start.
	if err := a.Start(Options{Gmail: true}); err == nil || !strings.Contains(err.Error(), "sign-in") {
		t.Fatalf("start during sign-in: %v", err)
	}
	a.CancelSignIn()
	if err := <-errc; err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("sign-in: %v", err)
	}
	rec.mu.Lock()
	ev, _ := rec.events["signinurl"][0].(SignInURL)
	rec.mu.Unlock()
	if ev.Role != "old" || !strings.HasPrefix(ev.URL, "https://") {
		t.Fatalf("event %+v", ev)
	}
}

func TestStopBeforeDriveSaysDriveDidNotStart(t *testing.T) {
	a, rec, _, _ := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.Startup(ctx)
	if err := a.Start(Options{Gmail: true, Drive: true}); err != nil {
		t.Fatal(err)
	}
	res := wait(t, rec)
	if len(res.Results) != 2 || !res.Results[1].Stopped || res.Results[1].Service != "Drive" {
		t.Fatalf("%+v", res)
	}
}

func TestSignInAndSpaceCheckDoNotOverlap(t *testing.T) {
	t.Setenv("GMIGRATE_CLIENT_ID", "test-client")
	t.Setenv("GMIGRATE_CLIENT_SECRET", "test-secret")
	a, rec, g, _ := setup(t)

	// A space check in progress keeps sign-in out.
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	g.SrcDrive.SetFault(func(*http.Request) (int, string) {
		once.Do(func() { close(entered) })
		<-release
		return 0, ""
	})
	errc := make(chan error, 1)
	go func() {
		_, err := a.CheckSpace()
		errc <- err
	}()
	<-entered
	if _, err := a.SignIn("old"); err == nil || !strings.Contains(err.Error(), "space check") {
		t.Fatalf("sign-in during space check: %v", err)
	}
	close(release)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	g.SrcDrive.SetFault(nil)

	// A waiting sign-in keeps the space check out.
	a.openBrowser = func(string) error { return errors.New("no browser") }
	go func() {
		_, err := a.SignIn("old")
		errc <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for rec.count("signinurl") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("sign-in did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := a.CheckSpace(); err == nil || !strings.Contains(err.Error(), "sign-in") {
		t.Fatalf("space check during sign-in: %v", err)
	}
	a.CancelSignIn()
	if err := <-errc; err == nil {
		t.Fatal("cancelled sign-in succeeded")
	}
}

// blockingEmitter holds the first "done" until released.
type blockingEmitter struct {
	inFirst, release chan struct{}
	once             sync.Once
	dones            chan struct{}
}

func (b *blockingEmitter) Emit(event string, _ any) {
	if event != "done" {
		return
	}
	first := false
	b.once.Do(func() { first = true })
	if first {
		close(b.inFirst)
		<-b.release
	}
	b.dones <- struct{}{}
}

func TestShutdownWaitsForAnEarlierRunStillReporting(t *testing.T) {
	a, _, _, _ := setup(t)
	em := &blockingEmitter{inFirst: make(chan struct{}), release: make(chan struct{}), dones: make(chan struct{}, 2)}
	a.emit = em
	if err := a.Start(Options{Gmail: true}); err != nil {
		t.Fatal(err)
	}
	<-em.inFirst
	// The first run is no longer "running", so a second one can start and
	// finish while the first is still sending its result.
	if err := a.Start(Options{Gmail: true}); err != nil {
		t.Fatal(err)
	}
	<-em.dones
	returned := make(chan struct{})
	go func() {
		a.Shutdown(context.Background())
		close(returned)
	}()
	select {
	case <-returned:
		t.Fatal("Shutdown returned while the first run was still sending its result")
	case <-time.After(200 * time.Millisecond):
	}
	close(em.release)
	<-em.dones
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return")
	}
}
