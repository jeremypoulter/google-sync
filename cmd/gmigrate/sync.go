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

	"google.golang.org/api/gmail/v1"

	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/gmailsync"
	"github.com/jeremypoulter/google-sync/internal/profile"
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
			printGaveUp(out, db)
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

// printGaveUp lists messages that are no longer retried, with their last
// error, so they can be found and copied by hand.
func printGaveUp(out io.Writer, db *state.DB) {
	failed, err := db.Failed(context.Background(), state.Gmail, 0)
	if err != nil {
		fmt.Fprintf(out, "  (could not list them: %v)\n", err)
		return
	}
	for _, it := range failed {
		if it.Attempts >= gmailsync.DefaultMaxAttempts {
			fmt.Fprintf(out, "  message %s: %s\n", it.SrcID, it.LastError)
		}
	}
}
