package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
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
			listing := ""
			if pr.Listing {
				listing = " (still listing)"
			}
			fmt.Fprintf(out, "  %d found%s, %d copied, %d already there, %d failed\n",
				pr.Listed, listing, pr.Copied, pr.Already, pr.Failed)
		},
	}
	sum, err := sy.Run(ctx)
	if p.GmailLabelPrefix == nil && sum != nil && sum.Listed > 0 {
		// Remember the prefix once anything may have been copied with it.
		p.GmailLabelPrefix = &labelPrefix
		if serr := p.Save(); serr != nil && err == nil {
			err = serr
		}
	}
	if sum != nil {
		fmt.Fprintf(out, "%d messages found: %d copied, %d already there, %d failed (took %s)\n",
			sum.Listed, sum.Copied, sum.Already, sum.Failed, time.Since(start).Round(time.Second))
		if sum.GaveUp > 0 {
			fmt.Fprintf(out, "%d messages failed on every attempt and are no longer retried; see the run report.\n", sum.GaveUp)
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
