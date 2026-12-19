// Package gui is the wizard's back end: the methods the web page calls
// (bound by Wails in cmd/gmigrate) and the events it listens to. It has no
// Wails dependency, so it builds and tests everywhere; the window itself is
// only built for Windows.
//
// Events sent to the page:
//
//	"progress" Progress  while a sync runs
//	"log"      string    a line for the run log
//	"done"     RunResult when a run ends
package gui

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jeremypoulter/google-sync/internal/app"
	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/drivesync"
	"github.com/jeremypoulter/google-sync/internal/gmailsync"
	"github.com/jeremypoulter/google-sync/internal/preflight"
	"github.com/jeremypoulter/google-sync/internal/state"
)

//go:embed all:frontend
var assets embed.FS

// Assets is the web page.
func Assets() fs.FS {
	sub, err := fs.Sub(assets, "frontend")
	if err != nil {
		panic(err)
	}
	return sub
}

// Emitter sends an event to the page.
type Emitter interface {
	Emit(event string, data any)
}

// App is bound to the page. Its exported methods are callable from
// JavaScript as window.go.gui.App.<Method>.
type App struct {
	sess        *app.Session
	emit        Emitter
	openBrowser func(string) error
	ctx         context.Context

	mu      sync.Mutex
	running context.CancelFunc
	// runs counts started runs until their "done" has been sent.
	runs sync.WaitGroup
	// signInCancel stops a sign-in that is waiting for the browser;
	// signInDone is closed once it has returned.
	signInCancel context.CancelFunc
	signInDone   chan struct{}
	// spaceChecks counts storage checks in progress.
	spaceChecks int
	// throttle for progress events
	lastProgress time.Time
}

// New makes the back end for a profile. openBrowser opens sign-in pages
// and reports.
func New(sess *app.Session, emit Emitter, openBrowser func(string) error) *App {
	return &App{sess: sess, emit: emit, openBrowser: openBrowser, ctx: context.Background()}
}

// Startup is called by the window with its context.
func (a *App) Startup(ctx context.Context) { a.ctx = ctx }

// shutdownWait is how long closing the window waits for a sync to stop.
var shutdownWait = 30 * time.Second

// Shutdown stops any running sync and waits for it to save its state and
// report, so closing the window mid-run is as safe as pressing Stop.
func (a *App) Shutdown(context.Context) {
	a.mu.Lock()
	if a.running != nil {
		a.running()
	}
	if a.signInCancel != nil {
		a.signInCancel()
	}
	a.mu.Unlock()
	finished := make(chan struct{})
	go func() {
		a.runs.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(shutdownWait):
	}
}

// RunInfo describes a service's last run.
type RunInfo struct {
	When    string `json:"when"`
	Outcome string `json:"outcome"`
	Copied  int    `json:"copied"`
	Failed  int    `json:"failed"`
}

// Info is what the page needs to decide where to start.
type Info struct {
	Profile     string   `json:"profile"`
	Version     string   `json:"version"`
	OldEmail    string   `json:"oldEmail"`
	NewEmail    string   `json:"newEmail"`
	LabelPrefix *string  `json:"labelPrefix"`
	Gmail       *RunInfo `json:"gmail"`
	Drive       *RunInfo `json:"drive"`
	Running     bool     `json:"running"`
}

// Info returns the profile's state.
func (a *App) Info() (*Info, error) {
	in := &Info{
		Profile: a.sess.Profile.Name, Version: config.Version,
		OldEmail: a.sess.Email(config.RoleOld), NewEmail: a.sess.Email(config.RoleNew),
		LabelPrefix: a.sess.SavedLabelPrefix(),
	}
	for svc, dst := range map[string]**RunInfo{state.Gmail: &in.Gmail, state.Drive: &in.Drive} {
		r, err := a.sess.LastRun(a.ctx, svc)
		if err != nil {
			return nil, err
		}
		if r != nil {
			*dst = &RunInfo{When: r.Started.Local().Format("Mon 2 Jan 15:04"), Outcome: r.Outcome,
				Copied: r.Counts.Copied + r.Counts.Updated, Failed: r.Counts.Failed}
			if r.Outcome == state.OutcomeRunning {
				(*dst).Outcome = "stopped"
			}
		}
	}
	a.mu.Lock()
	in.Running = a.running != nil
	a.mu.Unlock()
	return in, nil
}

// SignInURL is sent with "signinurl" when the browser could not be opened.
type SignInURL struct {
	Role string `json:"role"`
	URL  string `json:"url"`
}

// SignIn signs in to "old" or "new" in the browser and returns the address.
// If the browser cannot be opened, a "signinurl" event carries the address
// to open by hand, and the sign-in keeps waiting for it.
func (a *App) SignIn(role string) (string, error) {
	r, err := config.ParseRole(role)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	done := make(chan struct{})
	a.mu.Lock()
	if a.running != nil {
		a.mu.Unlock()
		return "", errors.New("wait for the sync to finish first")
	}
	if a.spaceChecks > 0 {
		a.mu.Unlock()
		return "", errors.New("wait for the space check to finish first")
	}
	prevCancel, prevDone := a.signInCancel, a.signInDone
	a.signInCancel, a.signInDone = cancel, done
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.signInDone == done {
			a.signInCancel, a.signInDone = nil, nil
		}
		a.mu.Unlock()
		close(done)
	}()
	// A sign-in still waiting is replaced: stop it and let it finish first,
	// so two never save at once.
	if prevCancel != nil {
		prevCancel()
		<-prevDone
	}
	open := func(u string) error {
		if err := a.openBrowser(u); err != nil {
			a.emit.Emit("signinurl", SignInURL{Role: string(r), URL: u})
			return err
		}
		return nil
	}
	id, err := a.sess.SignIn(ctx, r, app.SignInOptions{OpenBrowser: open, Timeout: 10 * time.Minute, Out: io.Discard})
	if errors.Is(err, context.Canceled) {
		return "", errors.New("sign-in cancelled")
	}
	if err != nil {
		return "", err
	}
	return id.Email, nil
}

// CancelSignIn stops waiting for a browser sign-in.
func (a *App) CancelSignIn() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.signInCancel != nil {
		a.signInCancel()
	}
}

// Space is the storage check, in the page's terms.
type Space struct {
	OldDrive  string `json:"oldDrive"`
	OldOther  string `json:"oldOther"`
	NewUsed   string `json:"newUsed"`
	NewLimit  string `json:"newLimit"`
	NewFree   string `json:"newFree"`
	Unlimited bool   `json:"unlimited"`
	// FitsDrive is false only when Drive alone clearly will not fit. Gmail
	// is never refused: its figure can include other people's use.
	FitsDrive bool   `json:"fitsDrive"`
	Verdict   string `json:"verdict"`
}

// CheckSpace measures both accounts.
//
// It uses the saved sign-ins (and may refresh their tokens), so it does not
// run while a sign-in is waiting, and a sign-in does not start while it runs.
func (a *App) CheckSpace() (*Space, error) {
	a.mu.Lock()
	if a.signInDone != nil {
		a.mu.Unlock()
		return nil, errors.New("finish or cancel the sign-in first")
	}
	a.spaceChecks++
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.spaceChecks--
		a.mu.Unlock()
	}()
	sp, err := a.sess.Space(a.ctx)
	if err != nil {
		return nil, err
	}
	return &Space{
		OldDrive: preflight.Bytes(sp.OldDrive), OldOther: preflight.Bytes(sp.OldOther),
		NewUsed: preflight.Bytes(sp.NewUsage), NewLimit: preflight.Bytes(sp.NewLimit), NewFree: preflight.Bytes(sp.Free()),
		Unlimited: sp.NewUnlimited, FitsDrive: !sp.SurelyTooBig(true),
		Verdict: sp.Verdict() + " " + preflight.Caveat,
	}, nil
}

// Options are what the person chose on the Choose screen.
type Options struct {
	Gmail            bool   `json:"gmail"`
	Drive            bool   `json:"drive"`
	LabelPrefix      string `json:"labelPrefix"`
	IncludeSpamTrash bool   `json:"includeSpamTrash"`
	DriveFolder      string `json:"driveFolder"`
	SkipSpaceCheck   bool   `json:"skipSpaceCheck"`
}

// Progress is sent while a run goes.
type Progress struct {
	Service string `json:"service"`
	Phase   string `json:"phase"` // "listing", "copying", "done"
	Found   int    `json:"found"`
	Copied  int    `json:"copied"`
	Updated int    `json:"updated"`
	Already int    `json:"already"`
	Failed  int    `json:"failed"`
}

// ServiceResult is one service's outcome.
type ServiceResult struct {
	Service string   `json:"service"`
	Summary string   `json:"summary"`
	Notes   []string `json:"notes"`
	Report  string   `json:"report"`
	Error   string   `json:"error"`
	// Stopped is true when the person pressed Stop.
	Stopped bool `json:"stopped"`
}

// RunResult is sent with "done".
type RunResult struct {
	Results []ServiceResult `json:"results"`
}

// Start begins a sync in the background. Progress and the result arrive
// as events.
func (a *App) Start(opt Options) error {
	if !opt.Gmail && !opt.Drive {
		return errors.New("choose Gmail, Drive or both")
	}
	a.mu.Lock()
	if a.running != nil {
		a.mu.Unlock()
		return errors.New("a sync is already running")
	}
	if a.signInDone != nil {
		a.mu.Unlock()
		return errors.New("finish or cancel the sign-in first")
	}
	ctx, cancel := context.WithCancel(a.ctx)
	a.running = cancel
	a.runs.Add(1)
	a.mu.Unlock()

	go func() {
		// Done only after "done" is sent, so Shutdown waits for every run,
		// including one still sending its result when another started.
		defer a.runs.Done()
		var res RunResult
		if opt.Gmail {
			res.Results = append(res.Results, a.runGmail(ctx, opt))
		}
		if opt.Drive {
			if ctx.Err() == nil {
				res.Results = append(res.Results, a.runDrive(ctx, opt))
			} else {
				res.Results = append(res.Results, ServiceResult{Service: "Drive", Stopped: true,
					Notes: []string{"Not started: Stop was pressed."}})
			}
		}
		// Not running any more before the page hears so, so it can start
		// again straight away.
		a.mu.Lock()
		a.running = nil
		a.mu.Unlock()
		cancel()
		a.emit.Emit("done", res)
	}()
	return nil
}

// Stop asks a running sync to stop; it ends with "done".
func (a *App) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running != nil {
		a.running()
	}
}

// OpenReport opens a run report (a CSV file) in its default program.
func (a *App) OpenReport(path string) error {
	rel, err := filepath.Rel(filepath.Join(a.sess.Profile.Dir, "reports"), filepath.Clean(path))
	if err != nil || rel != filepath.Base(rel) || !strings.HasSuffix(rel, ".csv") {
		return errors.New("not a report of this profile")
	}
	return a.openBrowser(path)
}

func (a *App) progress(p Progress, force bool) {
	a.mu.Lock()
	if !force && time.Since(a.lastProgress) < 250*time.Millisecond {
		a.mu.Unlock()
		return
	}
	a.lastProgress = time.Now()
	a.mu.Unlock()
	a.emit.Emit("progress", p)
}

type logWriter struct{ a *App }

func (w logWriter) Write(b []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		w.a.emit.Emit("log", line)
	}
	return len(b), nil
}

func (a *App) runGmail(ctx context.Context, opt Options) ServiceResult {
	out := ServiceResult{Service: "Gmail"}
	a.emit.Emit("log", "Gmail: starting")
	gopt := app.GmailOptions{
		IncludeSpamTrash: opt.IncludeSpamTrash, SkipSpaceCheck: opt.SkipSpaceCheck, Out: logWriter{a},
		Progress: func(p gmailsync.Progress) {
			phase := "copying"
			if p.Listing {
				phase = "listing"
			}
			a.progress(Progress{Service: "Gmail", Phase: phase, Found: p.Listed, Copied: p.Copied,
				Updated: p.Updated, Already: p.Already, Failed: p.Failed}, false)
		},
	}
	if a.sess.SavedLabelPrefix() == nil {
		gopt.LabelPrefix = &opt.LabelPrefix
	}
	res, err := a.sess.SyncGmail(ctx, gopt)
	if res != nil && res.Summary != nil {
		s := res.Summary
		a.progress(Progress{Service: "Gmail", Phase: "done", Found: s.Listed, Copied: s.Copied,
			Updated: s.Updated, Already: s.Already, Failed: s.Failed}, true)
		what := "messages checked"
		if s.Incremental {
			what = "changed messages"
		}
		out.Summary = fmt.Sprintf("%d %s: %d copied, %d labels updated, %d already there, %d failed",
			s.Listed, what, s.Copied, s.Updated, s.Already, s.Failed)
		if s.HistoryExpired {
			out.Notes = append(out.Notes, "Gmail no longer had the change history since the last run, so every message was checked.")
		}
		if s.DeletedAtSource > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d messages were deleted or trashed in the old account; they are kept in the new one.", s.DeletedAtSource))
		}
		if s.LabelsPending > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d label changes were not applied yet: sign in to the new account again, then sync again.", s.LabelsPending))
		}
		if s.GaveUp > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d messages failed every time and are no longer retried; see the report.", s.GaveUp))
		}
		out.Report = res.Report
		reportNote(&out, res.ReportErr)
	}
	a.finish(&out, err)
	return out
}

func (a *App) runDrive(ctx context.Context, opt Options) ServiceResult {
	out := ServiceResult{Service: "Drive"}
	a.emit.Emit("log", "Drive: starting")
	res, err := a.sess.SyncDrive(ctx, app.DriveOptions{
		Folder: strings.TrimSpace(opt.DriveFolder), SkipSpaceCheck: opt.SkipSpaceCheck, Out: logWriter{a},
		Progress: func(p drivesync.Progress) {
			phase := "copying"
			if p.Listing {
				phase = "listing"
			}
			a.progress(Progress{Service: "Drive", Phase: phase, Found: p.Listed, Copied: p.Copied + p.Folders,
				Updated: p.Updated, Already: p.Already, Failed: p.Failed}, false)
		},
	})
	if res != nil && res.Summary != nil {
		s := res.Summary
		a.progress(Progress{Service: "Drive", Phase: "done", Found: s.Listed, Copied: s.Copied + s.Folders,
			Updated: s.Updated, Already: s.Already, Failed: s.Failed}, true)
		what := "files and folders checked"
		if s.Incremental {
			what = "changed files and folders"
		}
		out.Summary = fmt.Sprintf("%d %s: %d folders made, %d files copied, %d updated, %d already there, %d not copyable, %d failed",
			s.Listed, what, s.Folders, s.Copied, s.Updated, s.Already, s.Skipped, s.Failed)
		if s.Conflicts > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d files were edited in both accounts and were left as they are in the new one. They are listed in the report.", s.Conflicts))
		}
		if s.DeletedAtSource > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d files or folders were deleted in the old account; they are kept in the new one.", s.DeletedAtSource))
		}
		if s.DeletedAtDest > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d files changed in the old account, but you had deleted their copies in the new one; they were left deleted.", s.DeletedAtDest))
		}
		if s.GaveUp > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d files failed every time and are no longer retried; see the report.", s.GaveUp))
		}
		if s.SharesLeft > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("%d temporary shares could not be removed; the next run removes them first.", s.SharesLeft))
		}
		out.Report = res.Report
		reportNote(&out, res.ReportErr)
	}
	a.finish(&out, err)
	return out
}

func reportNote(out *ServiceResult, err error) {
	if err != nil {
		out.Notes = append(out.Notes, "The run report could not be written: "+err.Error())
	}
}

func (a *App) finish(out *ServiceResult, err error) {
	var big *app.ErrTooBig
	switch {
	case errors.Is(err, context.Canceled):
		out.Stopped = true
		out.Notes = append(out.Notes, "Stopped. Sync again to carry on where it left off.")
	case errors.As(err, &big):
		out.Error = fmt.Sprintf("The old account's %s uses about %s, but the new account has only %s free. "+
			"Free up space or add Google One storage first, or tick \"Start even if it looks too big\" to copy as much as fits.",
			big.Service, preflight.Bytes(big.Need), preflight.Bytes(big.Free))
	case errors.Is(err, gmailsync.ErrNeedsSignIn):
		out.Error = "The new account's sign-in does not allow updating labels on copied mail. Sign in to the new account again, then sync again."
	case err != nil:
		out.Error = err.Error()
	}
	line := out.Service + ": " + out.Summary
	if out.Error != "" {
		line = out.Service + ": " + out.Error
	}
	a.emit.Emit("log", line)
}
