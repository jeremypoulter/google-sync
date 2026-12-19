package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/jeremypoulter/google-sync/internal/app"
	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/drivesync"
	"github.com/jeremypoulter/google-sync/internal/gmailsync"
	"github.com/jeremypoulter/google-sync/internal/preflight"
	"github.com/jeremypoulter/google-sync/internal/state"
)

// progressEvery is how often a running sync prints a progress line.
var progressEvery = 5 * time.Second

func (c *common) session() (*app.Session, error) {
	return app.Open(c.dataDir, c.profile, c.clientFile)
}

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
	s, err := c.session()
	if err != nil {
		return err
	}
	var want *string
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "label-prefix" {
			want = prefix
		}
	})
	if _, err := s.LabelPrefix(want); err != nil {
		return usageError("%v", err)
	}

	fmt.Fprintf(out, "Syncing Gmail: %s -> %s\n", accountEmail(s, config.RoleOld), accountEmail(s, config.RoleNew))
	start := time.Now()
	var mu sync.Mutex
	last := time.Now()
	res, err := s.SyncGmail(ctx, app.GmailOptions{
		LabelPrefix: want, IncludeSpamTrash: *spamTrash, Workers: *workers, SkipSpaceCheck: *skipSpace, Out: out,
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
	})
	if res != nil && res.Summary != nil {
		sum := res.Summary
		printReport(out, res.Report, res.ReportErr)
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
			printGaveUp(out, res.GaveUp, "message")
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(out, "Stopped. Run the same command again to carry on where it left off.")
		return nil
	case err != nil:
		return err
	case res.Summary.Failed > 0:
		fmt.Fprintln(out, "Run it again to retry the failed messages.")
	}
	return nil
}

func accountEmail(s *app.Session, r config.Role) string {
	if e := s.Email(r); e != "" {
		return e
	}
	return "(not signed in)"
}

func printReport(out io.Writer, path string, err error) {
	if err != nil {
		fmt.Fprintf(out, "Could not write the run report: %v\n", err)
		return
	}
	fmt.Fprintf(out, "Report: %s\n", path)
}

// printGaveUp lists items that are no longer retried, with their last
// error, so they can be found and copied by hand.
func printGaveUp(out io.Writer, items []state.Item, what string) {
	for _, it := range items {
		fmt.Fprintf(out, "  %s %s: %s\n", what, it.SrcID, it.LastError)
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
	s, err := c.session()
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "Syncing Drive: %s -> %s\n", accountEmail(s, config.RoleOld), accountEmail(s, config.RoleNew))
	start := time.Now()
	var mu sync.Mutex
	last := time.Now()
	res, err := s.SyncDrive(ctx, app.DriveOptions{
		Folder: *folder, Workers: *workers, SkipSpaceCheck: *skipSpace, Out: out,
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
	})
	if res != nil && res.Summary != nil {
		sum := res.Summary
		printReport(out, res.Report, res.ReportErr)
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
			printGaveUp(out, res.GaveUp, "file")
		}
		if sum.SharesLeft > 0 {
			fmt.Fprintf(out, "%d temporary shares could not be removed; the next run removes them first.\n", sum.SharesLeft)
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(out, "Stopped. Run the same command again to carry on where it left off.")
		return nil
	case err != nil:
		return err
	case res.Summary.Failed > 0:
		fmt.Fprintln(out, "Run it again to retry the failed files.")
	}
	return nil
}

func cmdReport(ctx context.Context, args []string, out io.Writer) error {
	var c common
	fs := newFlags("report", &c)
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	s, err := c.session()
	if err != nil {
		return err
	}
	var id int64
	switch len(pos) {
	case 0:
		// The most recent run of either service.
		for _, svc := range []string{state.Gmail, state.Drive} {
			r, err := s.LastRun(ctx, svc)
			if err != nil {
				return err
			}
			if r != nil && r.ID > id {
				id = r.ID
			}
		}
		if id == 0 {
			return fmt.Errorf("profile %q has not synced anything yet", s.Profile.Name)
		}
	case 1:
		id, err = strconv.ParseInt(pos[0], 10, 64)
		if err != nil || id <= 0 {
			return usageError("report needs a run number, e.g. \"gmigrate report 3\"")
		}
	default:
		return usageError("report takes at most one run number")
	}
	path, err := s.Report(ctx, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Report: %s\n", path)
	return nil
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
	s, err := c.session()
	if err != nil {
		return err
	}
	sp, err := s.Space(ctx)
	if err != nil {
		return err
	}
	printSpace(out, sp, accountEmail(s, config.RoleOld), accountEmail(s, config.RoleNew))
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
