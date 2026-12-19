// Package app is what the command line and the GUI share: one person's
// profile, signing in to their two accounts, the storage check, and running
// the Gmail and Drive syncs with their state file and run reports.
//
// Notes meant for the person (warnings, leftover-share clean-up) go to the
// Out writer in each call's options; the numbers come back in a Result.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"

	"github.com/jeremypoulter/google-sync/internal/auth"
	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/drivecopy"
	"github.com/jeremypoulter/google-sync/internal/drivesync"
	"github.com/jeremypoulter/google-sync/internal/gmailsync"
	"github.com/jeremypoulter/google-sync/internal/preflight"
	"github.com/jeremypoulter/google-sync/internal/profile"
	"github.com/jeremypoulter/google-sync/internal/report"
	"github.com/jeremypoulter/google-sync/internal/state"
	"github.com/jeremypoulter/google-sync/internal/tokenstore"
)

// Session is one opened profile.
type Session struct {
	Profile    *profile.Profile
	ClientFile string

	// mu guards the profile's accounts, checks and label prefix, which a
	// sign-in or a sync changes while a GUI may be reading them.
	mu sync.Mutex
	// newClients builds API clients; tests replace it.
	newClients func(ctx context.Context) (src, dst option.ClientOption, err error)
}

// Open opens (or creates) a profile.
func Open(dataDir, name, clientFile string) (*Session, error) {
	p, err := profile.Open(dataDir, name)
	if err != nil {
		return nil, err
	}
	return &Session{Profile: p, ClientFile: clientFile}, nil
}

// WithClients makes a session whose API clients come from fn instead of
// the stored sign-ins. For tests.
func WithClients(p *profile.Profile, fn func(ctx context.Context) (src, dst option.ClientOption, err error)) *Session {
	return &Session{Profile: p, newClients: fn}
}

// Email returns the signed-in address for a role, or "".
func (s *Session) Email(r config.Role) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.Profile.Accounts[r]; a != nil {
		return a.Email
	}
	return ""
}

// ErrNotSignedIn says which account still needs signing in to.
type ErrNotSignedIn struct{ Role config.Role }

func (e ErrNotSignedIn) Error() string {
	return fmt.Sprintf("%s account: not signed in (run: gmigrate signin %s)", e.Role, e.Role)
}

// Clients returns API client options for both accounts.
func (s *Session) Clients(ctx context.Context) (src, dst option.ClientOption, err error) {
	for _, r := range []config.Role{config.RoleOld, config.RoleNew} {
		if s.Email(r) == "" {
			return nil, nil, ErrNotSignedIn{r}
		}
	}
	if s.newClients != nil {
		return s.newClients(ctx)
	}
	for _, r := range []config.Role{config.RoleOld, config.RoleNew} {
		cfg, err := config.OAuthConfig(r, s.ClientFile)
		if err != nil {
			return nil, nil, err
		}
		hc, err := auth.Client(ctx, s.Profile, r, cfg)
		if err != nil {
			return nil, nil, err
		}
		if r == config.RoleOld {
			src = option.WithHTTPClient(hc)
		} else {
			dst = option.WithHTTPClient(hc)
		}
	}
	return src, dst, nil
}

// SignInOptions control a browser sign-in.
type SignInOptions struct {
	// Domain, if set, is the Workspace domain the old account must be on.
	Domain    string
	LoginHint string
	// Out gets the sign-in URL and progress text.
	Out io.Writer
	// OpenBrowser opens the sign-in page; nil prints the URL to Out.
	OpenBrowser func(url string) error
	Timeout     time.Duration
}

func checkFor(r config.Role) string {
	if r == config.RoleNew {
		return profile.CheckSignInNew
	}
	return profile.CheckSignInOld
}

// SignIn signs in to one of the profile's accounts in the browser, checks
// it is the right kind of account, and saves its token.
func (s *Session) SignIn(ctx context.Context, role config.Role, opt SignInOptions) (*auth.Identity, error) {
	p := s.Profile
	cfg, err := config.OAuthConfig(role, s.ClientFile)
	if err != nil {
		return nil, err
	}
	out := opt.Out
	if out == nil {
		out = io.Discard
	}
	tok, err := auth.SignIn(ctx, cfg, auth.SignInOptions{
		LoginHint: opt.LoginHint, Out: out, Timeout: opt.Timeout, OpenBrowser: opt.OpenBrowser,
	})
	if err != nil {
		s.mu.Lock()
		_ = p.SetCheck(checkFor(role), false, err.Error())
		s.mu.Unlock()
		return nil, err
	}
	id, err := auth.IdentityFromToken(tok)
	if err != nil {
		return nil, err
	}
	if err := s.commit(role, id, opt.Domain, &tokenstore.Record{Token: tok, ObtainedAt: time.Now().UTC()}); err != nil {
		return nil, err
	}
	return id, nil
}

// commit makes a checked identity and its token the profile's account for
// role. The token and profile.json change together: if saving the profile
// fails, the previous token, account and checks are put back.
func (s *Session) commit(role config.Role, id *auth.Identity, domain string, rec *tokenstore.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.accept(role, id, domain); err != nil {
		return err
	}
	p := s.Profile
	// Keep the previous token file's bytes as they are (even if it could
	// not be read as a token), so it can be put back exactly.
	path := p.TokenPath(role)
	prevTok, err := os.ReadFile(path)
	hadTok := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading the previous sign-in: %w", err)
	}
	prevAcct := p.Accounts[role]
	prevChecks := maps.Clone(p.Checks)
	if err := p.SaveToken(role, rec); err != nil {
		return err
	}
	p.ResetChecksForSignIn(role, id.Email)
	p.Accounts[role] = &profile.Account{Email: id.Email, Domain: id.HostedDomain, SignedInAt: rec.ObtainedAt}
	if err := p.SetCheck(checkFor(role), true, id.Email); err != nil {
		p.Accounts[role], p.Checks = prevAcct, prevChecks
		var rerr error
		if hadTok {
			rerr = writeFileAtomic(path, prevTok)
		} else if rerr = os.Remove(path); errors.Is(rerr, os.ErrNotExist) {
			rerr = nil
		}
		if rerr != nil {
			return fmt.Errorf("saving the sign-in: %w; ALSO could not put back the previous sign-in (%v), so sign in to the %s account again", err, rerr, role)
		}
		return fmt.Errorf("saving the sign-in: %w (nothing was changed)", err)
	}
	return nil
}

// Accept checks that a newly signed-in identity may become the profile's
// account for role: the right kind of account, not the other side's
// address, and (for a switch of old account) no temporary shares from the
// previous one still to remove.
func (s *Session) Accept(role config.Role, id *auth.Identity, domain string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accept(role, id, domain)
}

func (s *Session) accept(role config.Role, id *auth.Identity, domain string) error {
	p := s.Profile
	if err := auth.CheckRole(role, id, domain); err != nil {
		return fmt.Errorf("wrong account: %w. Nothing was saved; sign in again and pick the other account", err)
	}
	other := config.RoleNew
	if role == config.RoleNew {
		other = config.RoleOld
	}
	if a := p.Accounts[other]; a != nil && strings.EqualFold(a.Email, id.Email) {
		return fmt.Errorf("%s is already this profile's %s account", id.Email, other)
	}
	if role != config.RoleOld {
		return nil
	}
	a := p.Accounts[config.RoleOld]
	if a == nil || strings.EqualFold(a.Email, id.Email) {
		return nil
	}
	if mine, _ := p.PendingUnsharesFor(a.Email); len(mine) > 0 {
		return fmt.Errorf("%s still has a temporary Drive share to remove; sign in as %s and run `spike drive` first, then switch accounts", a.Email, a.Email)
	}
	n, err := sharesLeftBy(p.Dir, a.Email)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%s still has %d temporary Drive shares to remove; sync Drive as %s first, then switch accounts", a.Email, n, a.Email)
	}
	return nil
}

// writeFileAtomic replaces path with b, so a failure leaves the old file.
func writeFileAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".restore-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// sharesLeftBy counts temporary shares in the sync state made from the given
// old account that may still be in place.
func sharesLeftBy(profileDir, email string) (int, error) {
	if _, err := os.Stat(filepath.Join(profileDir, state.FileName)); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	db, err := state.Open(profileDir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	shares, err := db.Shares(context.Background())
	if err != nil {
		return 0, err
	}
	n := 0
	for _, sh := range shares {
		if strings.EqualFold(sh.SrcEmail, email) {
			n++
		}
	}
	return n, nil
}

// driveServices builds Drive clients for both accounts.
func (s *Session) driveServices(ctx context.Context) (src, dst *drive.Service, err error) {
	srcOpt, dstOpt, err := s.Clients(ctx)
	if err != nil {
		return nil, nil, err
	}
	if src, err = drive.NewService(ctx, srcOpt); err != nil {
		return nil, nil, err
	}
	if dst, err = drive.NewService(ctx, dstOpt); err != nil {
		return nil, nil, err
	}
	return src, dst, nil
}

// Space measures both accounts' storage.
func (s *Session) Space(ctx context.Context) (*preflight.Space, error) {
	src, dst, err := s.driveServices(ctx)
	if err != nil {
		return nil, err
	}
	return preflight.Measure(ctx, src, dst)
}

// ErrTooBig is returned by a first Drive sync that clearly will not fit.
type ErrTooBig struct {
	Service    string
	Need, Free int64
}

func (e *ErrTooBig) Error() string {
	return fmt.Sprintf("the old account's %s uses about %s, but the new account has only %s free. "+
		"Free up space or add Google One storage first, or skip the space check (--skip-space-check) to copy as much as fits",
		e.Service, preflight.Bytes(e.Need), preflight.Bytes(e.Free))
}

// firstRunSpaceCheck refuses a service's first sync if the old account's
// data clearly will not fit in the new account. A run that already started
// (even if interrupted) is not checked again: it only copies what is left,
// and running out of space stops it cleanly anyway.
func (s *Session) firstRunSpaceCheck(ctx context.Context, db *state.DB, service string, out io.Writer) error {
	if _, err := db.Cursor(ctx, service); err == nil {
		return nil
	}
	if started, err := db.HasItems(ctx, service); err != nil || started {
		return err
	}
	src, dst, err := s.driveServices(ctx)
	if err != nil {
		return err
	}
	return spaceCheck(ctx, src, dst, service, out)
}

// spaceCheck measures both accounts and refuses or warns for service.
func spaceCheck(ctx context.Context, src, dst *drive.Service, service string, out io.Writer) error {
	sp, err := preflight.Measure(ctx, src, dst)
	if err != nil {
		return err
	}
	gm, dr := service == state.Gmail, service == state.Drive
	switch {
	case sp.Fits(gm, dr):
		return nil
	case sp.SurelyTooBig(dr):
		return &ErrTooBig{Service: service, Need: sp.Need(gm, dr), Free: sp.Free()}
	}
	// Gmail's size is only an estimate (in a Workspace organisation it can
	// include other people's use), so warn rather than refuse.
	fmt.Fprintf(out, "WARNING: Google reports up to %s of Gmail and Photos in the old account, and the new one has %s free. "+
		"If it fills up, the sync stops and says so.\n", preflight.Bytes(sp.OldOther), preflight.Bytes(sp.Free()))
	return nil
}

// LastRun returns a service's most recent run, or nil.
func (s *Session) LastRun(ctx context.Context, service string) (*state.Run, error) {
	if _, err := os.Stat(filepath.Join(s.Profile.Dir, state.FileName)); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	db, err := state.Open(s.Profile.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	r, err := db.LastRun(ctx, service)
	if errors.Is(err, state.ErrNotFound) {
		return nil, nil
	}
	return r, err
}

// Report writes the CSV report of an earlier run again and returns its path.
func (s *Session) Report(ctx context.Context, runID int64) (string, error) {
	if _, err := os.Stat(filepath.Join(s.Profile.Dir, state.FileName)); errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("profile %q has not synced anything yet", s.Profile.Name)
	}
	db, err := state.Open(s.Profile.Dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	run, err := db.GetRun(ctx, runID)
	if errors.Is(err, state.ErrNotFound) {
		return "", fmt.Errorf("there is no run %d in this profile", runID)
	}
	if err != nil {
		return "", err
	}
	if run.Outcome == state.OutcomeRunning {
		// It may still be copying, and would write its own report at the
		// end; or it was cut off by a crash. Either way, write what it has
		// so far beside the final report, never over it.
		events, err := db.Events(ctx, runID)
		if err != nil {
			return "", fmt.Errorf("reading the run report: %w", err)
		}
		return report.SaveAs(s.Profile.Dir, run, events, "-so-far")
	}
	return saveReport(ctx, s.Profile.Dir, db, runID)
}

// saveReport writes a run's CSV report and returns its path. A run with no
// events still gets one (header only), so every run can be found.
func saveReport(ctx context.Context, dir string, db *state.DB, runID int64) (string, error) {
	run, err := db.GetRun(ctx, runID)
	if errors.Is(err, state.ErrNotFound) {
		return "", fmt.Errorf("there is no run %d in this profile", runID)
	}
	if err != nil {
		return "", fmt.Errorf("reading the run report: %w", err)
	}
	events, err := db.Events(ctx, runID)
	if err != nil {
		return "", fmt.Errorf("reading the run report: %w", err)
	}
	path, err := report.Save(dir, run, events)
	if err != nil {
		return "", fmt.Errorf("saving the run report: %w", err)
	}
	return path, nil
}

// Result is what a sync did, plus where its report is.
type Result[T any] struct {
	Summary *T
	Report  string
	// ReportErr is set if the report could not be written.
	ReportErr error
	// GaveUp lists the items no longer retried, with their last error.
	GaveUp []state.Item
	// GaveUpErr is set if they could not be listed.
	GaveUpErr error
}

// finish writes the run's report and lists the items given up on.
func (s *Session) finish(ctx context.Context, db *state.DB, runID int64, service string, maxAttempts, gaveUp int) (path string, reportErr error, items []state.Item, listErr error) {
	// The context may be cancelled (Stop); the report must still be written.
	ctx = context.WithoutCancel(ctx)
	path, reportErr = saveReport(ctx, s.Profile.Dir, db, runID)
	if gaveUp == 0 {
		return path, reportErr, nil, nil
	}
	failed, err := db.Failed(ctx, service, 0)
	if err != nil {
		return path, reportErr, nil, fmt.Errorf("listing them: %w", err)
	}
	for _, it := range failed {
		if it.Attempts >= maxAttempts {
			items = append(items, it)
		}
	}
	return path, reportErr, items, nil
}

// ErrLabelPrefixChange is returned when a different Gmail label prefix is
// asked for after the first sync.
type ErrLabelPrefixChange struct{ Prefix string }

func (e ErrLabelPrefixChange) Error() string {
	return fmt.Sprintf("this profile already syncs labels with prefix %q; changing it would put labels in two places", e.Prefix)
}

// GmailOptions control a Gmail sync.
type GmailOptions struct {
	// LabelPrefix, if not nil, is the prefix wanted for copied labels. It is
	// fixed by the first sync.
	LabelPrefix      *string
	IncludeSpamTrash bool
	Workers          int
	SkipSpaceCheck   bool
	Progress         func(gmailsync.Progress)
	// Out gets warnings.
	Out io.Writer
}

// SavedLabelPrefix is the Gmail label prefix fixed by the first sync, or
// nil before then.
func (s *Session) SavedLabelPrefix() *string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Profile.GmailLabelPrefix == nil {
		return nil
	}
	v := *s.Profile.GmailLabelPrefix
	return &v
}

// LabelPrefix is the prefix a Gmail sync would use given the one asked for
// (nil: none asked for).
func (s *Session) LabelPrefix(want *string) (string, error) {
	p := s.Profile
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case p.GmailLabelPrefix != nil && want != nil && *want != *p.GmailLabelPrefix:
		return "", ErrLabelPrefixChange{*p.GmailLabelPrefix}
	case p.GmailLabelPrefix != nil:
		return *p.GmailLabelPrefix, nil
	case want != nil:
		return *want, nil
	}
	return "", nil
}

// SyncGmail runs one Gmail sync.
func (s *Session) SyncGmail(ctx context.Context, opt GmailOptions) (*Result[gmailsync.Summary], error) {
	p := s.Profile
	out := orDiscard(opt.Out)
	prefix, err := s.LabelPrefix(opt.LabelPrefix)
	if err != nil {
		return nil, err
	}
	srcOpt, dstOpt, err := s.Clients(ctx)
	if err != nil {
		return nil, err
	}
	src, err := gmail.NewService(ctx, srcOpt)
	if err != nil {
		return nil, err
	}
	dst, err := gmail.NewService(ctx, dstOpt)
	if err != nil {
		return nil, err
	}
	db, err := state.Open(p.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	// Bind the state to the mailboxes the saved sign-ins actually reach,
	// not only to the addresses recorded in the profile.
	oldEmail, err := signedInAs(ctx, src, config.RoleOld, s.Email(config.RoleOld))
	if err != nil {
		return nil, err
	}
	newEmail, err := signedInAs(ctx, dst, config.RoleNew, s.Email(config.RoleNew))
	if err != nil {
		return nil, err
	}
	if err := db.BindAccounts(ctx, oldEmail, newEmail); err != nil {
		return nil, err
	}
	if !opt.SkipSpaceCheck {
		if err := s.firstRunSpaceCheck(ctx, db, state.Gmail, out); err != nil {
			return nil, err
		}
	}
	if err := s.fixPrefix(prefix); err != nil {
		return nil, err
	}
	sy := &gmailsync.Syncer{
		Src: src, Dst: dst, DB: db, Progress: opt.Progress,
		Opt: gmailsync.Options{LabelPrefix: prefix, IncludeSpamTrash: opt.IncludeSpamTrash, Workers: opt.Workers},
	}
	sum, err := sy.Run(ctx)
	res := &Result[gmailsync.Summary]{Summary: sum}
	if sum != nil {
		res.Report, res.ReportErr, res.GaveUp, res.GaveUpErr = s.finish(ctx, db, sum.RunID, state.Gmail, gmailsync.DefaultMaxAttempts, sum.GaveUp)
	}
	return res, err
}

// fixPrefix saves the label prefix before anything is copied with it, so
// even a crash mid-run cannot leave labels under two prefixes.
func (s *Session) fixPrefix(prefix string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.Profile
	if p.GmailLabelPrefix != nil {
		return nil
	}
	p.GmailLabelPrefix = &prefix
	if err := p.Save(); err != nil {
		p.GmailLabelPrefix = nil
		return err
	}
	return nil
}

// DriveOptions control a Drive sync.
type DriveOptions struct {
	// Folder is the ID of a folder in the new account to hold the old My
	// Drive; "" means the top of My Drive.
	Folder         string
	Workers        int
	SkipSpaceCheck bool
	Progress       func(drivesync.Progress)
	// Out gets warnings and notes about leftover temporary shares.
	Out io.Writer
}

// SyncDrive runs one Drive sync. Temporary shares an earlier run could not
// remove are removed first.
func (s *Session) SyncDrive(ctx context.Context, opt DriveOptions) (*Result[drivesync.Summary], error) {
	p := s.Profile
	out := orDiscard(opt.Out)
	src, dst, err := s.driveServices(ctx)
	if err != nil {
		return nil, err
	}
	db, err := state.Open(p.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	oldEmail, err := driveSignedInAs(ctx, src, config.RoleOld, s.Email(config.RoleOld))
	if err != nil {
		return nil, err
	}
	newEmail, err := driveSignedInAs(ctx, dst, config.RoleNew, s.Email(config.RoleNew))
	if err != nil {
		return nil, err
	}
	if err := db.BindAccounts(ctx, oldEmail, newEmail); err != nil {
		return nil, err
	}
	cp := &drivecopy.Copier{Src: src, Dst: dst, DstEmail: newEmail, Shares: noteRemoved{db}}
	if err := RemoveLeftoverShares(ctx, p, db, cp, out); err != nil {
		return nil, err
	}
	if !opt.SkipSpaceCheck {
		if err := s.firstRunSpaceCheck(ctx, db, state.Drive, out); err != nil {
			return nil, err
		}
	}
	sy := &drivesync.Syncer{
		Src: src, Dst: dst, DB: db, DstEmail: newEmail, SrcEmail: oldEmail, Progress: opt.Progress,
		Opt: drivesync.Options{DstFolder: opt.Folder, Workers: opt.Workers},
	}
	sum, err := sy.Run(ctx)
	res := &Result[drivesync.Summary]{Summary: sum}
	if sum != nil {
		res.Report, res.ReportErr, res.GaveUp, res.GaveUpErr = s.finish(ctx, db, sum.RunID, state.Drive, drivesync.DefaultMaxAttempts, sum.GaveUp)
	}
	return res, err
}

// noteRemoved lets the copier forget a share in the state once removed.
type noteRemoved struct{ db *state.DB }

func (n noteRemoved) IntendShare(context.Context, string) error { return nil }

func (n noteRemoved) ShareGranted(context.Context, string, string) error { return nil }

func (n noteRemoved) ShareRemoved(ctx context.Context, fileID string) error {
	return n.db.ShareRemoved(ctx, fileID)
}

// RemoveLeftoverShares removes temporary shares an earlier run could not
// remove (or may not have got to, after a crash): those in the profile from
// the spike, and those in the sync state if db is set. It fails if any are
// still in place, because a later copy could otherwise mistake a leftover
// temporary share for one the person made.
func RemoveLeftoverShares(ctx context.Context, p *profile.Profile, db *state.DB, cp *drivecopy.Copier, out io.Writer) error {
	srcAcct := p.Accounts[config.RoleOld]
	if srcAcct == nil {
		return ErrNotSignedIn{config.RoleOld}
	}
	out = orDiscard(out)
	left := 0
	if len(p.PendingUnshares) > 0 {
		mine, others := p.PendingUnsharesFor(srcAcct.Email)
		if len(others) > 0 {
			return fmt.Errorf("temporary shares from an earlier run belong to another old account (%s); sign in to that account again to remove them", others[0].SourceEmail)
		}
		var still []profile.PendingUnshare
		for _, pu := range mine {
			if err := cp.Unshare(ctx, pu.FileID, pu.PermID); err != nil {
				fmt.Fprintf(out, "Still cannot remove the temporary share on %s: %v\n", pu.FileID, err)
				still = append(still, pu)
				continue
			}
			fmt.Fprintf(out, "Removed a leftover temporary share on %s\n", pu.FileID)
		}
		p.PendingUnshares = still
		if err := p.Save(); err != nil {
			return err
		}
		left += len(still)
	}
	if db != nil {
		shares, err := db.Shares(ctx)
		if err != nil {
			return err
		}
		for _, sh := range shares {
			if !strings.EqualFold(sh.SrcEmail, srcAcct.Email) {
				return fmt.Errorf("temporary shares from an earlier run belong to another old account (%s); sign in to that account again to remove them", sh.SrcEmail)
			}
			var err error
			if sh.PermID != "" {
				err = cp.Unshare(ctx, sh.FileID, sh.PermID)
			} else {
				err = cp.RemoveShareTo(ctx, sh.FileID)
			}
			if err != nil {
				fmt.Fprintf(out, "Still cannot remove the temporary share on %s: %v\n", sh.FileID, err)
				left++
				continue
			}
			fmt.Fprintf(out, "Removed a leftover temporary share on %s\n", sh.FileID)
		}
	}
	if left > 0 {
		return errors.New("temporary shares from an earlier run are still in place; try again later")
	}
	return nil
}

// signedInAs asks Gmail which mailbox a sign-in reaches and checks that it
// is the one the profile recorded.
func signedInAs(ctx context.Context, svc *gmail.Service, r config.Role, saved string) (string, error) {
	prof, err := svc.Users.GetProfile("me").Context(ctx).Do()
	if err != nil {
		return "", fmt.Errorf("checking the %s account's sign-in: %w", r, err)
	}
	if !strings.EqualFold(prof.EmailAddress, saved) {
		return "", fmt.Errorf("the saved sign-in for the %s account reaches %s, but the profile records %s; run \"gmigrate signin %s\" again", r, prof.EmailAddress, saved, r)
	}
	return prof.EmailAddress, nil
}

// driveSignedInAs asks Drive which account a sign-in reaches and checks that
// it is the one the profile recorded.
func driveSignedInAs(ctx context.Context, svc *drive.Service, r config.Role, saved string) (string, error) {
	about, err := svc.About.Get().Fields("user(emailAddress)").Context(ctx).Do()
	if err != nil {
		return "", fmt.Errorf("checking the %s account's sign-in: %w", r, err)
	}
	if about.User == nil || !strings.EqualFold(about.User.EmailAddress, saved) {
		got := "an unknown account"
		if about.User != nil {
			got = about.User.EmailAddress
		}
		return "", fmt.Errorf("the saved sign-in for the %s account reaches %s, but the profile records %s; run \"gmigrate signin %s\" again", r, got, saved, r)
	}
	return about.User.EmailAddress, nil
}

func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}
