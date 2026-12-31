package seed

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"fmt"
	"image/jpeg"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/mail"
	"os"
	"slices"
	"strings"
	"testing"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/gmail/v1"

	"github.com/jeremypoulter/google-sync/internal/drivesync"
	"github.com/jeremypoulter/google-sync/internal/fakedrive"
	"github.com/jeremypoulter/google-sync/internal/fakegmail"
	"github.com/jeremypoulter/google-sync/internal/gmailsync"
	"github.com/jeremypoulter/google-sync/internal/state"
)

const (
	oldEmail = "test@family.example"
	newEmail = "new@gmail.example"
	small    = 1000 // stands in for the two big sizes
)

func openState(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedGmail(t *testing.T, svc *gmail.Service, want Result) string {
	t.Helper()
	var out bytes.Buffer
	res, err := Gmail(context.Background(), svc, svc, oldEmail, small, &out)
	if err != nil || *res != want {
		t.Fatalf("got %+v, want %+v, err %v\n%s", *res, want, err, out.String())
	}
	return out.String()
}

func seedDrive(t *testing.T, svc *drive.Service, want Result) string {
	t.Helper()
	var out bytes.Buffer
	res, err := Drive(context.Background(), svc, newEmail, small, &out)
	if err != nil || *res != want {
		t.Fatalf("got %+v, want %+v, err %v\n%s", *res, want, err, out.String())
	}
	return out.String()
}

func subject(t *testing.T, raw []byte) string {
	t.Helper()
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	s, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// mailbox maps each subject to its sorted label names. The thread's emails
// share a subject, so those are joined.
func mailbox(t *testing.T, s *fakegmail.Server) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	for _, m := range s.Messages() {
		subj := subject(t, m.Raw)
		if _, ok := got[subj]; !ok {
			got[subj] = nil // so an email without labels is compared too
		}
		for _, l := range m.Labels {
			got[subj] = append(got[subj], s.LabelName(l))
		}
		slices.Sort(got[subj])
	}
	return got
}

func TestGmailSeedThenSync(t *testing.T) {
	src, srcSvc := fakegmail.New(t)
	dst, dstSvc := fakegmail.New(t)
	seedGmail(t, srcSvc, Result{Added: 22})
	if len(src.Imported) != 0 {
		t.Error("used messages.import; the old account must only see messages.insert")
	}
	seedGmail(t, srcSvc, Result{Already: 22})

	threads := map[string]int{}
	for _, m := range src.Messages() {
		threads[m.Thread]++
	}
	if len(threads) != 18 { // 17 single emails and one thread of 5
		t.Errorf("%d threads, want 18: %v", len(threads), threads)
	}

	sy := &gmailsync.Syncer{Src: srcSvc, Dst: dstSvc, DB: openState(t)}
	sum, err := sy.Run(context.Background())
	if err != nil || sum.Copied != 20 || sum.Failed != 0 {
		t.Fatalf("sync: %+v %v", sum, err)
	}
	want := mailbox(t, src)
	delete(want, "G11 In Spam")
	delete(want, "G11 In Trash")
	got := mailbox(t, dst)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("synced mailbox:\n got %v\nwant %v", got, want)
	}
	if l := got["G08 Three labels, starred, important"]; !slices.Equal(l, []string{"IMPORTANT", "INBOX", "Receipts", "STARRED", "To do", "Travel"}) {
		t.Errorf("G08 labels: %v", l)
	}
}

func TestDriveSeedThenSync(t *testing.T) {
	src, srcSvc := fakedrive.New(t, oldEmail, "s")
	dst, dstSvc := fakedrive.New(t, newEmail, "d")
	dst.Source = src
	seedDrive(t, srcSvc, Result{Added: 17})
	seedDrive(t, srcSvc, Result{Already: 17})

	sy := &drivesync.Syncer{Src: srcSvc, Dst: dstSvc, DB: openState(t), SrcEmail: oldEmail, DstEmail: newEmail}
	sum, err := sy.Run(context.Background())
	if err != nil || sum.Listed != 16 || sum.Folders != 5 || sum.Copied != 10 || sum.Skipped != 1 || sum.Failed != 0 {
		t.Fatalf("sync: %+v %v", sum, err)
	}
	var paths []string
	for _, f := range dst.Files(true) {
		paths = append(paths, dst.Path(f.ID))
	}
	slices.Sort(paths)
	want := []string{
		"GMigrate seed",
		"GMigrate seed/D01 Google Doc",
		"GMigrate seed/D02 Google Sheet",
		"GMigrate seed/D06 document.pdf",
		"GMigrate seed/D06 large.bin",
		"GMigrate seed/D06 photo.jpg",
		"GMigrate seed/D07 Mum's récipes.docx",
		"GMigrate seed/D08 Empty folder",
		"GMigrate seed/D08 Level 1",
		"GMigrate seed/D08 Level 1/D08 Level 2",
		"GMigrate seed/D08 Level 1/D08 Level 2/D08 Level 3",
		"GMigrate seed/D08 Level 1/D08 Level 2/D08 Level 3/D08 three.txt",
		"GMigrate seed/D08 Level 1/D08 Level 2/D08 two.txt",
		"GMigrate seed/D08 Level 1/D08 one.txt",
		"GMigrate seed/D13 shared.txt",
	}
	if !slices.Equal(paths, want) {
		t.Errorf("synced files:\n got %q\nwant %q", paths, want)
	}
	// Only D13 is still shared: its share was there before the sync.
	for _, f := range src.Files(true) {
		if n := len(src.Get(f.ID).Perms); (n > 0) != strings.HasPrefix(f.Name, "D13") {
			t.Errorf("%s has %d shares after the sync", f.Name, n)
		}
	}
}

func TestDriveFinishesHalfMadeItems(t *testing.T) {
	src, svc := fakedrive.New(t, oldEmail, "s")
	// Sharing and trashing fail, as if the first run was cut off there.
	src.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPatch || r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/permissions") {
			return http.StatusForbidden, "forbidden"
		}
		return 0, ""
	})
	out := seedDrive(t, svc, Result{Added: 15, Failed: 2})
	if !strings.Contains(out, "FAILED") {
		t.Errorf("failures not reported:\n%s", out)
	}
	src.SetFault(nil)
	seedDrive(t, svc, Result{Already: 17})
	if n := len(src.Files(true)); n != 17 {
		t.Errorf("%d files, want 17", n)
	}
	for _, f := range src.Files(true) {
		if f.Trashed != strings.HasPrefix(f.Name, "D14") {
			t.Errorf("%s: trashed %v", f.Name, f.Trashed)
		}
		if strings.HasPrefix(f.Name, "D13") && len(src.Get(f.ID).Perms) != 1 {
			t.Error("D13 is not shared")
		}
	}
}

func TestMissingFolderAndThreadStartAreReported(t *testing.T) {
	src, svc := fakedrive.New(t, oldEmail, "s")
	src.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPost {
			return http.StatusForbidden, "forbidden"
		}
		return 0, ""
	})
	if out := seedDrive(t, svc, Result{Failed: 17}); !strings.Contains(out, "D00, which it needs, is missing") {
		t.Errorf("got:\n%s", out)
	}
	mbox, msvc := fakegmail.New(t)
	mbox.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPost {
			return http.StatusForbidden, "forbidden"
		}
		return 0, ""
	})
	if out := seedGmail(t, msvc, Result{Failed: 22}); !strings.Contains(out, "G05-1, which it answers, is missing") {
		t.Errorf("got:\n%s", out)
	}
}

func TestStopsOnDailyQuota(t *testing.T) {
	src, svc := fakedrive.New(t, oldEmail, "s")
	posts := 0
	src.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPost {
			posts++
			return http.StatusForbidden, "storageQuotaExceeded"
		}
		return 0, ""
	})
	if _, err := Drive(context.Background(), svc, newEmail, small, io.Discard); err == nil || posts != 1 {
		t.Fatalf("err %v after %d creates, want an error after 1", err, posts)
	}
}

// parts returns the decoded MIME parts of a message by file name, or by
// content type for those without one.
func parts(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	kind, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	decode := func(r io.Reader) []byte {
		b, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, r))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if !strings.HasPrefix(kind, "multipart/") {
		return map[string][]byte{kind: decode(m.Body)}
	}
	got := map[string][]byte{}
	mr := multipart.NewReader(m.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			return got
		}
		if err != nil {
			t.Fatal(err)
		}
		name := p.FileName()
		if name == "" {
			name, _, _ = mime.ParseMediaType(p.Header.Get("Content-Type"))
		}
		got[name] = decode(p)
	}
}

func TestRawMessages(t *testing.T) {
	ids := map[string]bool{}
	for _, e := range Emails(small) {
		if ids[e.ID] {
			t.Errorf("%s is used twice", e.ID)
		}
		ids[e.ID] = true
		raw := e.Raw(oldEmail, nil)
		if subject(t, raw) != e.Subject {
			t.Errorf("%s: subject %q", e.ID, subject(t, raw))
		}
		m, _ := mail.ReadMessage(bytes.NewReader(raw))
		if d, err := m.Header.Date(); err != nil || !d.Equal(e.Date) {
			t.Errorf("%s: date %v %v", e.ID, d, err)
		}
		if from := m.Header.Get("From"); strings.Contains(from, oldEmail) != e.Sent {
			t.Errorf("%s: from %s, sent %v", e.ID, from, e.Sent)
		}
		got := parts(t, raw)
		if e.Body != "" && string(got["text/plain"]) != e.Body {
			t.Errorf("%s: body %q", e.ID, got["text/plain"])
		}
		for _, a := range e.Attachments {
			if !bytes.Equal(got[a.Name], a.Content) {
				t.Errorf("%s: attachment %s differs", e.ID, a.Name)
			}
		}
		if e.Invite != bytes.Contains(got["text/calendar"], []byte("METHOD:REQUEST\r\n")) {
			t.Errorf("%s: invitation %q", e.ID, got["text/calendar"])
		}
	}
	reply := Emails(small)[4]
	m, _ := mail.ReadMessage(bytes.NewReader(reply.Raw(oldEmail, []string{"a@x", "b@x"})))
	if m.Header.Get("In-Reply-To") != "<b@x>" || m.Header.Get("References") != "<a@x> <b@x>" {
		t.Errorf("%s: headers %v", reply.ID, m.Header)
	}
}

func TestGeneratedFilesAreValid(t *testing.T) {
	if _, err := jpeg.Decode(bytes.NewReader(JPEG())); err != nil {
		t.Error(err)
	}
	z, err := zip.NewReader(bytes.NewReader(DOCX()), int64(len(DOCX())))
	if err != nil || len(z.File) != 3 {
		t.Errorf("docx: %v", err)
	}
	if !bytes.HasPrefix(PDF(), []byte("%PDF-1.4")) {
		t.Error("not a PDF")
	}
}

// TestDocsMatchData keeps docs/seed-data.md true: people compare real
// accounts with it, so every ID, name and checksum in the data must be there.
// It also catches a Go release that generates different bytes.
func TestDocsMatchData(t *testing.T) {
	b, err := os.ReadFile("../../docs/seed-data.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	need := func(what, s string) {
		t.Helper()
		if !strings.Contains(doc, s) {
			t.Errorf("docs/seed-data.md does not mention %s %q", what, s)
		}
	}
	sum := func(r io.Reader) string {
		h := md5.New()
		if _, err := io.Copy(h, r); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", h.Sum(nil))
	}
	for _, e := range Emails(LargeAttachment) {
		need("subject", strings.TrimPrefix(e.Subject, "Re: "))
		for _, l := range e.Labels {
			need("label", l)
		}
		for _, a := range e.Attachments {
			need("attachment", a.Name)
			need("checksum of "+a.Name, sum(bytes.NewReader(a.Content)))
		}
	}
	for _, f := range Files(LargeFile) {
		need("file", f.Name)
		if f.Content != nil && f.Upload == "" {
			need("checksum of "+f.Name, sum(f.Content()))
		}
	}
}
