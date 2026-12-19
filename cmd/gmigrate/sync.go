package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"

	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/drivecopy"
	"github.com/jeremypoulter/google-sync/internal/drivesync"
	"github.com/jeremypoulter/google-sync/internal/gmailsync"
	"github.com/jeremypoulter/google-sync/internal/preflight"
	"github.com/jeremypoulter/google-sync/internal/profile"
	"github.com/jeremypoulter/google-sync/internal/report"
	"github.com/jeremypoulter/google-sync/internal/state"
)

// progressEvery is how often a running sync prints a progress line.
var progressEvery = 5 * time.Second

func cmdSyncGmail(ctx context.Context, args []string, out io.Writer) error {
	var c common
	fs := newFlags("sync gmail", &c)
	prefix := fs.String("label-prefix", "", `prefix for user labels in the new account, e.g. "Old/" (first run only; kept afterwards)`)
	spamTrash := fs.Bool("include-spam-trash", false, "also copy Spam and Trash")
	workers := fs.Int("workers", 4, "messages copied at once")
	skipSpace := fs.Bool("skip-space-check", false, "start the first sync even if it looks too big for the new account")
	if _, err := parseInterspersed(fs, args); err != nil {
		return err
	}
	p, err := c.open()
	if err != nil {
		return err
	}

	prefixSet := false
	fs.Visit(func(f *flag.Flag) { prefixSet = prefixSet || f.Name == "label-prefix" })
	labelPrefix := *prefix
	if p.GmailLabelPrefix != nil {
		if prefixSet && *prefix != *p.GmailLabelPrefix {
			return usageError("this profile already syncs labels with prefix %q; changing it would put labels in two places", *p.GmailLabelPrefix)
		}
		labelPrefix = *p.GmailLabelPrefix
	}

	srcOpt, dstOpt, err := clients(ctx, &c, p)
	if err != nil {
		return err
	}
	src, err := gmail.NewService(ctx, srcOpt)
	if err != nil {
		return err
	}
	dst, err := gmail.NewService(ctx, dstOpt)
	if err != nil {
		return err
	}
	db, err := state.Open(p.Dir)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	// Bind the state to the mailboxes the saved sign-ins actually reach,
	// not only to the addresses recorded in the profile.
	oldEmail, err := signedInAs(ctx, src, config.RoleOld, accountEmail(p, config.RoleOld))
	if err != nil {
		return err
	}
	newEmail, err := signedInAs(ctx, dst, config.RoleNew, accountEmail(p, config.RoleNew))
	if err != nil {
		return err
	}
	if err := db.BindAccounts(ctx, oldEmail, newEmail); err != nil {
		return err
	}
	if err := firstRunSpaceCheck(ctx, srcOpt, dstOpt, db, state.Gmail, *skipSpace, out); err != nil {
		return err
	}
	if p.GmailLabelPrefix == nil {
		// Fix the prefix before anything is copied with it, so even a crash
		// mid-run cannot leave labels under two prefixes.
		p.GmailLabelPrefix = &labelPrefix
		if err := p.Save(); err != nil {
			return err
		}
	}

	fmt.Fprintf(out, "Syncing Gmail: %s -> %s\n", accountEmail(p, config.RoleOld), accountEmail(p, config.RoleNew))
	start := time.Now()
	var mu sync.Mutex
	last := time.Now()
	sy := &gmailsync.Syncer{
		Src: src, Dst: dst, DB: db,
		Opt: gmailsync.Options{
			LabelPrefix: labelPrefix, IncludeSpamTrash: *spamTrash, Workers: *workers,
		},
		Progress: func(pr gmailsync.Progress) {
			mu.Lock()
			defer mu.Unlock()
			if time.Since(last) < progressEvery {
				return
			}
			last = time.Now()
			listing, what := "", "messages"
			if pr.Listing {
				listing = " (still listing)"
			}
			if pr.Incremental {
				what = "changed messages"
			}
			fmt.Fprintf(out, "  %d %s found%s, %d copied, %d labels updated, %d already there, %d failed\n",
				pr.Listed, what, listing, pr.Copied, pr.Updated, pr.Already, pr.Failed)
		},
	}
	sum, err := sy.Run(ctx)
	if sum != nil {
		saveReport(p, db, sum.RunID, out)
	}
	if sum != nil {
		if sum.HistoryExpired {
			fmt.Fprintln(out, "Gmail no longer has the change history since the last run, so every message was checked.")
		}
		what := "messages"
		if sum.Incremental {
			what = "changed messages since the last sync"
		}
		fmt.Fprintf(out, "%d %s: %d copied, %d labels updated, %d already there, %d failed (took %s)\n",
			sum.Listed, what, sum.Copied, sum.Updated, sum.Already, sum.Failed, time.Since(start).Round(time.Second))
		if sum.DeletedAtSource > 0 {
			fmt.Fprintf(out, "%d copied messages were deleted or trashed in the old account; they are kept in the new one.\n", sum.DeletedAtSource)
		}
		if sum.LabelsPending > 0 {
			fmt.Fprintf(out, "%d label changes were not applied yet: the new account's sign-in does not allow it.\n", sum.LabelsPending)
		}
		if sum.GaveUp > 0 {
			fmt.Fprintf(out, "%d messages failed on every attempt and are no longer retried:\n", sum.GaveUp)
			printGaveUp(out, db, state.Gmail, "message", gmailsync.DefaultMaxAttempts)
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(out, "Stopped. Run the same command again to carry on where it left off.")
		return nil
	case err != nil:
		return err
	case sum.Failed > 0:
		fmt.Fprintln(out, "Run it again to retry the failed messages.")
	}
	return nil
}

func accountEmail(p *profile.Profile, r config.Role) string {
	if a := p.Accounts[r]; a != nil {
		return a.Email
	}
	return "(not signed in)"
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

// printGaveUp lists messages that are no longer retried, with their last
// error, so they can be found and copied by hand.
func printGaveUp(out io.Writer, db *state.DB, service, what string, maxAttempts int) {
	failed, err := db.Failed(context.Background(), service, 0)
	if err != nil {
		fmt.Fprintf(out, "  (could not list them: %v)\n", err)
		return
	}
	for _, it := range failed {
		if it.Attempts >= maxAttempts {
			fmt.Fprintf(out, "  %s %s: %s\n", what, it.SrcID, it.LastError)
		}
	}
}

func cmdSyncDrive(ctx context.Context, args []string, out io.Writer) error {
	var c common
	fs := newFlags("sync drive", &c)
	folder := fs.String("folder", "", "folder ID in the new account to put the old My Drive in (default: My Drive)")
	workers := fs.Int("workers", 4, "files copied at once")
	skipSpace := fs.Bool("skip-space-check", false, "start the first sync even if it looks too big for the new account")
	if _, err := parseInterspersed(fs, args); err != nil {
		return err
	}
	p, err := c.open()
	if err != nil {
		return err
	}
	dstAcct, srcAcct := p.Accounts[config.RoleNew], p.Accounts[config.RoleOld]
	if dstAcct == nil {
		return errors.New("new account: not signed in (run: gmigrate signin new)")
	}
	if srcAcct == nil {
		return errNotSignedIn
	}
	srcOpt, dstOpt, err := clients(ctx, &c, p)
	if err != nil {
		return err
	}
	src, err := drive.NewService(ctx, srcOpt)
	if err != nil {
		return err
	}
	dst, err := drive.NewService(ctx, dstOpt)
	if err != nil {
		return err
	}
	db, err := state.Open(p.Dir)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	oldEmail, err := driveSignedInAs(ctx, src, config.RoleOld, srcAcct.Email)
	if err != nil {
		return err
	}
	newEmail, err := driveSignedInAs(ctx, dst, config.RoleNew, dstAcct.Email)
	if err != nil {
		return err
	}
	if err := db.BindAccounts(ctx, oldEmail, newEmail); err != nil {
		return err
	}
	if err := removeLeftoverShares(ctx, p, db, &drivecopy.Copier{Src: src, Dst: dst, DstEmail: newEmail, Shares: noteRemoved{db}}, out); err != nil {
		return err
	}
	if err := firstRunSpaceCheck(ctx, srcOpt, dstOpt, db, state.Drive, *skipSpace, out); err != nil {
		return err
	}

	fmt.Fprintf(out, "Syncing Drive: %s -> %s\n", srcAcct.Email, dstAcct.Email)
	start := time.Now()
	var mu sync.Mutex
	last := time.Now()
	sy := &drivesync.Syncer{
		Src: src, Dst: dst, DB: db, DstEmail: newEmail, SrcEmail: oldEmail,
		Opt: drivesync.Options{DstFolder: *folder, Workers: *workers},
		Progress: func(pr drivesync.Progress) {
			mu.Lock()
			defer mu.Unlock()
			if time.Since(last) < progressEvery {
				return
			}
			last = time.Now()
			listing := ""
			if pr.Listing {
				listing = " (still listing)"
			}
			fmt.Fprintf(out, "  %d found%s, %d folders made, %d copied, %d updated, %d already there, %d failed\n",
				pr.Listed, listing, pr.Folders, pr.Copied, pr.Updated, pr.Already, pr.Failed)
		},
	}
	sum, err := sy.Run(ctx)
	if sum != nil {
		saveReport(p, db, sum.RunID, out)
		what := "files and folders"
		if sum.Incremental {
			what = "changed files and folders since the last sync"
		}
		fmt.Fprintf(out, "%d %s: %d folders made, %d copied, %d updated, %d already handled, %d not copyable, %d failed (took %s)\n",
			sum.Listed, what, sum.Folders, sum.Copied, sum.Updated, sum.Already, sum.Skipped, sum.Failed, time.Since(start).Round(time.Second))
		if sum.Conflicts > 0 {
			fmt.Fprintf(out, "WARNING: %d files were edited in both accounts and were left as they are in the new one.\n", sum.Conflicts)
		}
		if sum.DeletedAtSource > 0 {
			fmt.Fprintf(out, "%d copied files or folders were deleted or trashed in the old account; they are kept in the new one.\n", sum.DeletedAtSource)
		}
		if sum.DeletedAtDest > 0 {
			fmt.Fprintf(out, "%d files changed in the old account, but you had deleted their copies in the new one; they were left deleted.\n", sum.DeletedAtDest)
		}
		if sum.GaveUp > 0 {
			fmt.Fprintf(out, "%d files failed on every attempt and are no longer retried:\n", sum.GaveUp)
			printGaveUp(out, db, state.Drive, "file", drivesync.DefaultMaxAttempts)
		}
	}
	if sum != nil && sum.SharesLeft > 0 {
		fmt.Fprintf(out, "%d temporary shares could not be removed; the next run removes them first.\n", sum.SharesLeft)
	}
	switch {
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(out, "Stopped. Run the same command again to carry on where it left off.")
		return nil
	case err != nil:
		return err
	case sum.Failed > 0:
		fmt.Fprintln(out, "Run it again to retry the failed files.")
	}
	return nil
}

// noteRemoved lets the copier forget a share in the state once removed.
type noteRemoved struct{ db *state.DB }

func (n noteRemoved) IntendShare(context.Context, string) error { return nil }

func (n noteRemoved) ShareGranted(context.Context, string, string) error { return nil }

func (n noteRemoved) ShareRemoved(ctx context.Context, fileID string) error {
	return n.db.ShareRemoved(ctx, fileID)
}

// firstRunSpaceCheck refuses a service's first sync if the old account's
// data clearly will not fit in the new account. A run that already started
// (even if interrupted) is not checked again: it only copies what is left,
// and running out of space stops it cleanly anyway.
func firstRunSpaceCheck(ctx context.Context, srcOpt, dstOpt option.ClientOption, db *state.DB, service string, skip bool, out io.Writer) error {
	if skip {
		return nil
	}
	if _, err := db.Cursor(ctx, service); err == nil {
		return nil
	}
	if started, err := db.HasItems(ctx, service); err != nil || started {
		return err
	}
	src, err := drive.NewService(ctx, srcOpt)
	if err != nil {
		return err
	}
	dst, err := drive.NewService(ctx, dstOpt)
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
		return fmt.Errorf("the old account's %s uses about %s, but the new account has only %s free. "+
			"Free up space or add Google One storage first, or add --skip-space-check to copy as much as fits",
			service, preflight.Bytes(sp.Need(gm, dr)), preflight.Bytes(sp.Free()))
	}
	// Gmail's size is only an estimate (in a Workspace organisation it can
	// include other people's use), so warn rather than refuse.
	fmt.Fprintf(out, "WARNING: Google reports up to %s of Gmail and Photos in the old account, and the new one has %s free. "+
		"If it fills up, the sync stops and says so.\n", preflight.Bytes(sp.OldOther), preflight.Bytes(sp.Free()))
	return nil
}

// saveReport writes the run's CSV report into the profile and says where.
func saveReport(p *profile.Profile, db *state.DB, runID int64, out io.Writer) {
	ctx := context.Background()
	run, err := db.GetRun(ctx, runID)
	if err != nil {
		fmt.Fprintf(out, "Could not read the run report: %v\n", err)
		return
	}
	events, err := db.Events(ctx, runID)
	if err != nil {
		fmt.Fprintf(out, "Could not read the run report: %v\n", err)
		return
	}
	path, err := report.Save(p.Dir, run, events)
	if err != nil {
		fmt.Fprintf(out, "Could not save the run report: %v\n", err)
		return
	}
	fmt.Fprintf(out, "Report: %s\n", path)
}

// orName prefers the address Google answered for over the saved one.
func orName(live, saved string) string {
	if live != "" {
		return live
	}
	return saved
}

func cmdCheck(ctx context.Context, args []string, out io.Writer) error {
	var c common
	fs := newFlags("check", &c)
	if _, err := parseInterspersed(fs, args); err != nil {
		return err
	}
	p, err := c.open()
	if err != nil {
		return err
	}
	srcOpt, dstOpt, err := clients(ctx, &c, p)
	if err != nil {
		return err
	}
	src, err := drive.NewService(ctx, srcOpt)
	if err != nil {
		return err
	}
	dst, err := drive.NewService(ctx, dstOpt)
	if err != nil {
		return err
	}
	sp, err := preflight.Measure(ctx, src, dst)
	if err != nil {
		return err
	}
	printSpace(out, sp, accountEmail(p, config.RoleOld), accountEmail(p, config.RoleNew))
	return nil
}

// printSpace prints what gmigrate check found.
func printSpace(out io.Writer, sp *preflight.Space, oldName, newName string) {
	fmt.Fprintf(out, "Old account (%s):\n", orName(sp.OldEmail, oldName))
	fmt.Fprintf(out, "  Drive:           %s\n", preflight.Bytes(sp.OldDrive))
	fmt.Fprintf(out, "  Gmail (+Photos): up to %s (in a Workspace organisation this can include other people's use)\n", preflight.Bytes(sp.OldOther))
	fmt.Fprintf(out, "New account (%s):\n", orName(sp.NewEmail, newName))
	if sp.NewUnlimited {
		fmt.Fprintf(out, "  %s used, no storage limit reported\n", preflight.Bytes(sp.NewUsage))
	} else {
		fmt.Fprintf(out, "  %s used of %s, %s free\n", preflight.Bytes(sp.NewUsage), preflight.Bytes(sp.NewLimit), preflight.Bytes(sp.Free()))
	}
	switch {
	case sp.Fits(true, true):
		fmt.Fprintln(out, "Everything should fit.")
	case sp.SurelyTooBig(true):
		fmt.Fprintln(out, "Drive alone will NOT fit. Free up space in the old account or add Google One storage to the new one.")
	default:
		// Only the Gmail figure, an upper bound, is over the free space.
		fmt.Fprintln(out, "Drive fits, but Gmail might not: Google's Gmail figure is an upper bound, so it may still fit. "+
			"If the new account fills up, the sync stops and says so.")
	}
	fmt.Fprintln(out, "Copies of Google Docs, Sheets and Slides use storage in the new account, even old ones that did not count in the old account. Photos are counted here but not copied until M3.")
}
