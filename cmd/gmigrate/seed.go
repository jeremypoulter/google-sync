package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"

	"github.com/jeremypoulter/google-sync/internal/auth"
	"github.com/jeremypoulter/google-sync/internal/browser"
	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/retry"
	"github.com/jeremypoulter/google-sync/internal/seed"
)

// cmdSeedTest fills a test old account with known data. It is the only
// command that adds anything to the old account, so the account must be
// named on the command line as well as signed in.
func cmdSeedTest(ctx context.Context, args []string, out io.Writer) error {
	var c common
	fs := newFlags("seed-test", &c)
	account := fs.String("account", "", "address of the TEST old account to fill (required; must be this profile's old account)")
	only := fs.String("only", "", "seed just gmail or just drive (default: both)")
	noBrowser := fs.Bool("no-browser", false, "print the sign-in URL instead of opening a browser")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to wait for the browser sign-in to finish")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageError("seed-test takes no arguments, only flags; got %q", pos[0])
	}
	if *account == "" {
		return usageError("seed-test adds emails and files to the old account, so name the test account to fill: --account test@your-domain")
	}
	if *only != "" && *only != "gmail" && *only != "drive" {
		return usageError("unknown service %q: use --only gmail or --only drive", *only)
	}
	p, err := c.open()
	if err != nil {
		return err
	}
	oldAcct, newAcct := p.Accounts[config.RoleOld], p.Accounts[config.RoleNew]
	if oldAcct == nil {
		return errors.New("old account: not signed in (run: gmigrate signin old)")
	}
	if !strings.EqualFold(oldAcct.Email, *account) {
		return fmt.Errorf("profile %q is signed in to %s, not %s; nothing was added. Use the test account's --profile", p.Name, oldAcct.Email, *account)
	}
	if newAcct == nil && *only != "gmail" {
		return errors.New("new account: not signed in (run: gmigrate signin new); one seeded file is shared with it")
	}
	cfg, err := config.OAuthConfig(config.RoleOld, c.clientFile)
	if err != nil {
		return err
	}
	saved, err := auth.Client(ctx, p, config.RoleOld, cfg)
	if err != nil {
		return err
	}
	// Check the live accounts, not only the addresses in the profile: the
	// old one is written to, and a file is shared with the new one.
	dr, err := drive.NewService(ctx, option.WithHTTPClient(saved))
	if err != nil {
		return err
	}
	if err := seedReaches(ctx, dr, config.RoleOld, oldAcct.Email); err != nil {
		return err
	}
	if *only != "gmail" {
		newCfg, err := config.OAuthConfig(config.RoleNew, c.clientFile)
		if err != nil {
			return err
		}
		hc, err := auth.Client(ctx, p, config.RoleNew, newCfg)
		if err != nil {
			return err
		}
		newDrive, err := drive.NewService(ctx, option.WithHTTPClient(hc))
		if err != nil {
			return err
		}
		if err := seedReaches(ctx, newDrive, config.RoleNew, newAcct.Email); err != nil {
			return err
		}
	}

	var total seed.Result
	add := func(r *seed.Result) {
		total.Added += r.Added
		total.Already += r.Already
		total.Failed += r.Failed
	}
	if *only != "drive" {
		opt := auth.SignInOptions{LoginHint: oldAcct.Email, Out: out, Timeout: *timeout, OneRun: true}
		if !*noBrowser {
			opt.OpenBrowser = browser.Open
		}
		writer, err := seedSignIn(ctx, c.clientFile, oldAcct.Email, opt)
		if err != nil {
			return err
		}
		read, err := gmail.NewService(ctx, option.WithHTTPClient(saved))
		if err != nil {
			return err
		}
		write, err := gmail.NewService(ctx, option.WithHTTPClient(writer))
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Adding emails to %s:\n", oldAcct.Email)
		r, err := seed.Gmail(ctx, read, write, oldAcct.Email, seed.LargeAttachment, out)
		add(r)
		if err != nil {
			return seedStopped(ctx, err)
		}
	}
	if *only != "gmail" {
		fmt.Fprintf(out, "Adding files to %s's My Drive (one is %d MB, so this can take a few minutes):\n", oldAcct.Email, seed.LargeFile>>20)
		r, err := seed.Drive(ctx, dr, newAcct.Email, seed.LargeFile, out)
		add(r)
		if err != nil {
			return seedStopped(ctx, err)
		}
	}
	fmt.Fprintf(out, "%d added, %d already there, %d failed.\n", total.Added, total.Already, total.Failed)
	if total.Failed > 0 {
		return errors.New("some items could not be added; run the same command again to retry them")
	}
	fmt.Fprintln(out, "docs/seed-data.md lists what a sync should make of these.")
	return nil
}

// seedReaches checks that a saved sign-in reaches the account it should.
func seedReaches(ctx context.Context, svc *drive.Service, r config.Role, email string) error {
	about, err := svc.About.Get().Fields("user(emailAddress)").Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("checking the %s account's sign-in: %w", r, err)
	}
	if about.User == nil || !strings.EqualFold(about.User.EmailAddress, email) {
		return fmt.Errorf("the saved %s-account sign-in does not reach %s; nothing was added. Run \"gmigrate signin %s\" again", r, email, r)
	}
	return nil
}

func seedStopped(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return errors.New("stopped; run the same command again to add the rest")
	}
	return err
}

// seedSignIn asks for permission to add mail to the test account. The
// saved old-account sign-in is read only for Gmail, on purpose, so this is a
// sign-in of its own that lasts for one run and is never written to disk.
func seedSignIn(ctx context.Context, clientFile, email string, opt auth.SignInOptions) (*http.Client, error) {
	cfg, err := config.OAuthConfig(config.RoleOld, clientFile)
	if err != nil {
		return nil, err
	}
	cfg.Scopes = config.SeedScopes
	fmt.Fprintf(opt.Out, "GMigrate can only read %s's mail, so adding test emails needs one extra sign-in.\n", email)
	fmt.Fprintln(opt.Out, "It is used for this run only and is not saved. Tick every box.")
	fmt.Fprintln(opt.Out)
	tok, err := auth.SignIn(ctx, cfg, opt)
	if err != nil {
		return nil, err
	}
	id, err := auth.IdentityFromToken(tok)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(id.Email, email) {
		return nil, fmt.Errorf("you signed in as %s, not %s; nothing was added. Run the command again and pick %s", id.Email, email, email)
	}
	hc := oauth2.NewClient(ctx, cfg.TokenSource(ctx, tok))
	hc.Transport = &retry.Transport{Base: hc.Transport}
	return hc, nil
}
