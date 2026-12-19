package app

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"

	"github.com/jeremypoulter/google-sync/internal/auth"
	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/fakedrive"
	"github.com/jeremypoulter/google-sync/internal/fakegmail"
	"github.com/jeremypoulter/google-sync/internal/fakegoogle"
	"github.com/jeremypoulter/google-sync/internal/profile"
	"github.com/jeremypoulter/google-sync/internal/state"
	"github.com/jeremypoulter/google-sync/internal/tokenstore"
)

const gb = 1_000_000_000

type world struct {
	*fakegoogle.World
	sess *Session
}

func newWorld(t *testing.T) *world {
	t.Helper()
	g := fakegoogle.New(t)
	p, err := profile.Open(t.TempDir(), "kid1")
	if err != nil {
		t.Fatal(err)
	}
	p.Accounts[config.RoleOld] = &profile.Account{Email: fakegoogle.OldEmail, Domain: "family.example"}
	p.Accounts[config.RoleNew] = &profile.Account{Email: fakegoogle.NewEmail}
	return &world{
		World: g,
		sess: WithClients(p, func(context.Context) (option.ClientOption, option.ClientOption, error) {
			return g.Src, g.Dst, nil
		}),
	}
}

func TestSyncGmailKeepsPrefixAndWritesReport(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.SrcMail.Add(fakegmail.Raw("a@example", "a"), "INBOX", w.SrcMail.AddLabel("Receipts"))

	old := "Old/"
	res, err := w.sess.SyncGmail(ctx, GmailOptions{LabelPrefix: &old})
	if err != nil {
		t.Fatal(err)
	}
	if res.Summary.Copied != 1 || res.Report == "" || res.ReportErr != nil {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(res.Report); err != nil {
		t.Fatalf("report: %v", err)
	}
	if p := w.sess.Profile.GmailLabelPrefix; p == nil || *p != "Old/" {
		t.Fatalf("prefix not kept: %v", p)
	}
	other := "Archive/"
	if _, err := w.sess.SyncGmail(ctx, GmailOptions{LabelPrefix: &other}); !errors.As(err, new(ErrLabelPrefixChange)) {
		t.Fatalf("err %v, want ErrLabelPrefixChange", err)
	}
	// No prefix given: the stored one is used. Nothing changed, so the
	// second run still gets a (header-only) report.
	res, err = w.sess.SyncGmail(ctx, GmailOptions{})
	if err != nil || res.Report == "" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestSyncRefusesSignInThatReachesAnotherAccount(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.sess.Profile.Accounts[config.RoleNew].Email = "someone@gmail.example"
	if _, err := w.sess.SyncGmail(ctx, GmailOptions{}); err == nil || !strings.Contains(err.Error(), "gmigrate signin new") {
		t.Fatalf("gmail: %v", err)
	}
	if _, err := w.sess.SyncDrive(ctx, DriveOptions{}); err == nil || !strings.Contains(err.Error(), "gmigrate signin new") {
		t.Fatalf("drive: %v", err)
	}
	if w.sess.Profile.GmailLabelPrefix != nil {
		t.Fatal("prefix fixed by a run that never started")
	}
}

func TestFirstDriveSyncRefusedIfTooBig(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.SrcDrive.SetQuota(fakedrive.Quota{Usage: 20 * gb, UsageInDrive: 18 * gb})
	w.SrcDrive.AddFile(&fakedrive.File{Name: "x.txt", Content: "x"})

	_, err := w.sess.SyncDrive(ctx, DriveOptions{})
	var big *ErrTooBig
	if !errors.As(err, &big) || big.Service != state.Drive || big.Free != 14*gb {
		t.Fatalf("err %v", err)
	}
	if len(w.DstDrive.Files(false)) != 0 {
		t.Fatalf("copied despite refusal: %v", w.DstDrive.Files(false))
	}
	res, err := w.sess.SyncDrive(ctx, DriveOptions{SkipSpaceCheck: true})
	if err != nil || res.Summary.Copied != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	// Once the first sync has run, later ones are not checked.
	if _, err := w.sess.SyncDrive(ctx, DriveOptions{}); err != nil {
		t.Fatalf("second run: %v", err)
	}
}

func TestGmailSpaceOnlyWarns(t *testing.T) {
	// Pooled Workspace storage: usage is the whole organisation's.
	w := newWorld(t)
	ctx := context.Background()
	w.SrcDrive.SetQuota(fakedrive.Quota{Usage: 100 * gb, UsageInDrive: 1 * gb})
	w.SrcMail.Add(fakegmail.Raw("a@example", "a"), "INBOX")
	var out bytes.Buffer
	res, err := w.sess.SyncGmail(ctx, GmailOptions{Out: &out})
	if err != nil || res.Summary.Copied != 1 || !strings.Contains(out.String(), "WARNING") {
		t.Fatalf("%+v %v %q", res, err, out.String())
	}
}

func TestLeftoverSharesRemovedNextRun(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	id := w.SrcDrive.AddFile(&fakedrive.File{Name: "x.txt", Content: "x"})
	w.SrcDrive.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete {
			return http.StatusInternalServerError, "backendError"
		}
		return 0, ""
	})
	res, err := w.sess.SyncDrive(ctx, DriveOptions{})
	if err != nil || res.Summary.Copied != 1 || res.Summary.SharesLeft != 1 || len(w.SrcDrive.Get(id).Perms) != 1 {
		t.Fatalf("%+v %v perms %v", res.Summary, err, w.SrcDrive.Get(id).Perms)
	}

	// Switching the old account now is refused: its shares would be lost.
	err = w.sess.Accept(config.RoleOld, &auth.Identity{Email: "other@family.example", HostedDomain: "family.example"}, "")
	if err == nil || !strings.Contains(err.Error(), "temporary Drive share") {
		t.Fatalf("switch: %v", err)
	}

	w.SrcDrive.SetFault(nil)
	var out strings.Builder
	if _, err := w.sess.SyncDrive(ctx, DriveOptions{Out: &out}); err != nil {
		t.Fatal(err)
	}
	if len(w.SrcDrive.Get(id).Perms) != 0 || !strings.Contains(out.String(), "Removed a leftover") {
		t.Fatalf("perms %v out %q", w.SrcDrive.Get(id).Perms, out.String())
	}
	if err := w.sess.Accept(config.RoleOld, &auth.Identity{Email: "other@family.example", HostedDomain: "family.example"}, ""); err != nil {
		t.Fatalf("switch after clean-up: %v", err)
	}
}

func TestAcceptRefusesSameAddressOnBothSides(t *testing.T) {
	w := newWorld(t)
	err := w.sess.Accept(config.RoleNew, &auth.Identity{Email: strings.ToUpper(fakegoogle.OldEmail)}, "")
	if err == nil || !strings.Contains(err.Error(), "already this profile's old account") {
		t.Fatalf("err %v", err)
	}
}

func TestReportRewritesAnEarlierRun(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if _, err := w.sess.Report(ctx, 1); err == nil || !strings.Contains(err.Error(), "not synced") {
		t.Fatalf("before any run: %v", err)
	}
	w.SrcMail.Add(fakegmail.Raw("a@example", "a"), "INBOX")
	res, err := w.sess.SyncGmail(ctx, GmailOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(res.Report); err != nil {
		t.Fatal(err)
	}
	path, err := w.sess.Report(ctx, res.Summary.RunID)
	if err != nil || path != res.Report {
		t.Fatalf("%q %v, want %q", path, err, res.Report)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if _, err := w.sess.Report(ctx, 99); err == nil || !strings.Contains(err.Error(), "no run 99") {
		t.Fatalf("missing run: %v", err)
	}
	last, err := w.sess.LastRun(ctx, state.Gmail)
	if err != nil || last == nil || last.ID != res.Summary.RunID {
		t.Fatalf("last run %+v %v", last, err)
	}
	if r, err := w.sess.LastRun(ctx, state.Drive); err != nil || r != nil {
		t.Fatalf("drive last run %+v %v", r, err)
	}
}

func TestClientsNeedsBothSignIns(t *testing.T) {
	s, err := Open(t.TempDir(), "x", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Clients(context.Background())
	var ns ErrNotSignedIn
	if !errors.As(err, &ns) || ns.Role != config.RoleOld {
		t.Fatalf("err %v", err)
	}
}

func TestSignedInAsChecksTheLiveMailbox(t *testing.T) {
	_, svc := fakegmail.New(t)
	ctx := context.Background()
	got, err := signedInAs(ctx, svc, config.RoleNew, "ME@example.com")
	if err != nil || got != "me@example.com" {
		t.Fatalf("matching sign-in: %q %v", got, err)
	}
	if _, err := signedInAs(ctx, svc, config.RoleNew, "someone@example.com"); err == nil || !strings.Contains(err.Error(), "gmigrate signin new") {
		t.Fatalf("mismatched sign-in: %v", err)
	}
}

func TestDriveSignedInAsChecksTheLiveAccount(t *testing.T) {
	_, svc := fakedrive.New(t, "me@example.com", "n")
	ctx := context.Background()
	got, err := driveSignedInAs(ctx, svc, config.RoleOld, "Me@Example.com")
	if err != nil || got != "me@example.com" {
		t.Fatalf("matching sign-in: %q %v", got, err)
	}
	if _, err := driveSignedInAs(ctx, svc, config.RoleOld, "other@example.com"); err == nil || !strings.Contains(err.Error(), "gmigrate signin old") {
		t.Fatalf("mismatched sign-in: %v", err)
	}
}

func TestSaveReportEvenWithoutEvents(t *testing.T) {
	dir := t.TempDir()
	db, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	id, err := db.StartRun(ctx, state.Gmail)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EndRun(ctx, id, state.OutcomeCompleted); err != nil {
		t.Fatal(err)
	}
	path, err := saveReport(ctx, dir, db, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestFailedSignInSaveChangesNothing(t *testing.T) {
	w := newWorld(t)
	p := w.sess.Profile
	oldRec := &tokenstore.Record{Token: &oauth2.Token{RefreshToken: "old-account"}, ObtainedAt: time.Now().UTC()}
	if err := p.SaveToken(config.RoleOld, oldRec); err != nil {
		t.Fatal(err)
	}
	// A directory where profile.json.tmp goes makes the profile save fail.
	if err := os.Mkdir(filepath.Join(p.Dir, "profile.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	id := &auth.Identity{Email: "other@family.example", HostedDomain: "family.example"}
	rec := &tokenstore.Record{Token: &oauth2.Token{RefreshToken: "other-account"}, ObtainedAt: time.Now().UTC()}
	if err := w.sess.commit(config.RoleOld, id, "", rec); err == nil {
		t.Fatal("commit succeeded")
	}
	if got := w.sess.Email(config.RoleOld); got != fakegoogle.OldEmail {
		t.Fatalf("account changed to %s", got)
	}
	tok, err := p.LoadToken(config.RoleOld)
	if err != nil || tok.Token.RefreshToken != "old-account" {
		t.Fatalf("token %+v %v", tok, err)
	}
}

func TestReportOfAnUnfinishedRunIsWrittenBeside(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	db, err := state.Open(w.sess.Profile.Dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.StartRun(ctx, state.Gmail)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	path, err := w.sess.Report(ctx, id)
	if err != nil || !strings.HasSuffix(path, "-so-far.csv") {
		t.Fatalf("%q %v", path, err)
	}
}

func TestFailedSignInSaveKeepsAnUnreadableToken(t *testing.T) {
	w := newWorld(t)
	p := w.sess.Profile
	path := p.TokenPath(config.RoleOld)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	junk := []byte("not a token this build can read")
	if err := os.WriteFile(path, junk, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(p.Dir, "profile.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	id := &auth.Identity{Email: "other@family.example", HostedDomain: "family.example"}
	rec := &tokenstore.Record{Token: &oauth2.Token{RefreshToken: "other-account"}, ObtainedAt: time.Now().UTC()}
	err := w.sess.commit(config.RoleOld, id, "", rec)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("commit: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, junk) {
		t.Fatalf("token file %q %v", got, err)
	}
}
