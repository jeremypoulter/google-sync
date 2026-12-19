package drivesync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jeremypoulter/google-sync/internal/drivecopy"
	"github.com/jeremypoulter/google-sync/internal/fakedrive"
	"github.com/jeremypoulter/google-sync/internal/state"
)

const dstEmail = "me@gmail.example"

type env struct {
	src, dst *fakedrive.Server
	db       *state.DB
	sy       *Syncer
}

func setup(t *testing.T) *env {
	t.Helper()
	src, srcSvc := fakedrive.New(t, "me@family.example", "s")
	dst, dstSvc := fakedrive.New(t, dstEmail, "d")
	dst.Source = src
	src.PageSize = 5
	db, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e := &env{src: src, dst: dst, db: db}
	e.sy = &Syncer{Src: srcSvc, Dst: dstSvc, DB: db, DstEmail: dstEmail, SrcEmail: "me@family.example", Opt: Options{Workers: 3}}
	return e
}

// seed builds:
//
//	A/            a1.txt
//	A/B/          b1.txt, Plan (Doc)
//	A/B/C/        c1.txt
//	top.txt
//	link (shortcut), Not mine (shared with me), Old (trashed)
func (e *env) seed() map[string]string {
	ids := map[string]string{}
	ids["A"] = e.src.AddFolder("A", "")
	ids["B"] = e.src.AddFolder("B", ids["A"])
	ids["C"] = e.src.AddFolder("C", ids["B"])
	ids["a1"] = e.src.AddFile(&fakedrive.File{Name: "a1.txt", Parents: []string{ids["A"]}, Content: "a1"})
	ids["b1"] = e.src.AddFile(&fakedrive.File{Name: "b1.txt", Parents: []string{ids["B"]}, Content: "b1"})
	ids["plan"] = e.src.AddFile(&fakedrive.File{Name: "Plan", MimeType: "application/vnd.google-apps.document", Parents: []string{ids["B"]}})
	ids["c1"] = e.src.AddFile(&fakedrive.File{Name: "c1.txt", Parents: []string{ids["C"]}, Content: "c1"})
	ids["top"] = e.src.AddFile(&fakedrive.File{Name: "top.txt", Content: "top"})
	ids["link"] = e.src.AddFile(&fakedrive.File{Name: "link", MimeType: "application/vnd.google-apps.shortcut"})
	ids["theirs"] = e.src.AddFile(&fakedrive.File{Name: "Not mine", NotOwned: true, Content: "x"})
	ids["old"] = e.src.AddFile(&fakedrive.File{Name: "Old", Trashed: true, Content: "x"})
	return ids
}

func (e *env) dstPaths() []string {
	var out []string
	for _, f := range e.dst.Files(false) {
		out = append(out, e.dst.Path(f.ID))
	}
	slices.Sort(out)
	return out
}

func TestFullSyncRecreatesTree(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ids := e.seed()

	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"A", "A/B", "A/B/C", "A/B/C/c1.txt", "A/B/Plan", "A/B/b1.txt", "A/a1.txt", "top.txt"}
	if got := e.dstPaths(); !slices.Equal(got, want) {
		t.Fatalf("destination tree\n got %v\nwant %v", got, want)
	}
	if sum.Folders != 3 || sum.Copied != 5 || sum.Skipped != 1 || sum.Failed != 0 {
		t.Fatalf("summary %+v", sum)
	}
	// Every copy carries its source ID; temporary shares are gone.
	for _, f := range e.dst.Files(false) {
		if f.AppProps[drivecopy.PropSrcID] == "" {
			t.Errorf("%s has no srcId", f.Name)
		}
	}
	for _, k := range []string{"a1", "b1", "plan", "c1", "top"} {
		if p := e.src.Get(ids[k]).Perms; len(p) != 0 {
			t.Errorf("%s still shared: %+v", k, p)
		}
	}
	if c, err := e.db.Cursor(ctx, state.Drive); err != nil || c == "" {
		t.Errorf("cursor %q %v", c, err)
	}
	ev, _ := e.db.Events(ctx, sum.RunID)
	if !slices.ContainsFunc(ev, func(x state.Event) bool { return x.Kind == state.EventSkipped && x.Name == "link" }) {
		t.Error("shortcut not reported")
	}

	// Again: nothing copied.
	copies := e.dst.Copies
	sum, err = e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Copied != 0 || sum.Folders != 0 || e.dst.Copies != copies {
		t.Fatalf("second run %+v", sum)
	}
}

func TestIntoFolder(t *testing.T) {
	e := setup(t)
	e.seed()
	into := e.dst.AddFolder("From old account", "")
	e.sy.Opt.DstFolder = into
	if _, err := e.sy.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, p := range e.dstPaths() {
		if !strings.HasPrefix(p, "From old account") {
			t.Errorf("%s outside the target folder", p)
		}
	}
}

func TestLostStateRebuildsWithoutDuplicates(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed()
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	before := e.dstPaths()
	db2, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db2.Close() }()
	e.sy.DB = db2
	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Copied != 0 || sum.Folders != 0 {
		t.Fatalf("rebuild run %+v", sum)
	}
	if got := e.dstPaths(); !slices.Equal(got, before) {
		t.Fatalf("tree changed:\n%v\n%v", before, got)
	}
}

func TestFailuresRetriedAndFolderFailureBlocksChildren(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ids := e.seed()
	var folderCreates atomic.Int32
	e.dst.SetFault(func(r *http.Request) (int, string) {
		// Fail creating the first folder (A) once.
		if r.Method == http.MethodPost && r.URL.Path == "/files" && folderCreates.Add(1) == 1 {
			return http.StatusBadRequest, "invalid"
		}
		return 0, ""
	})
	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A failed, so B and C and their four files failed; top.txt copied.
	if sum.Copied != 1 || sum.Failed != 7 {
		t.Fatalf("first run %+v", sum)
	}
	if it, _ := e.db.Get(ctx, state.Drive, ids["c1"]); it == nil || it.Status != state.StatusFailed {
		t.Fatalf("c1 %+v", it)
	}
	e.dst.SetFault(nil)
	sum, err = e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Copied != 4 || sum.Folders != 3 || sum.Failed != 0 {
		t.Fatalf("second run %+v", sum)
	}
	if n := len(e.dstPaths()); n != 8 {
		t.Fatalf("dest %v", e.dstPaths())
	}
}

func TestCancelThenResume(t *testing.T) {
	e := setup(t)
	for i := range 30 {
		e.src.AddFile(&fakedrive.File{Name: "f" + string(rune('a'+i%26)) + string(rune('0'+i/26)), Content: "x"})
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.sy.Progress = func(p Progress) {
		if p.Copied >= 5 {
			cancel()
		}
	}
	if _, err := e.sy.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	e.sy.Progress = nil
	// Let requests the cancelled run left in flight land first, as they
	// would long before a real next run.
	e.src.Settle(t)
	e.dst.Settle(t)
	if _, err := e.sy.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(e.dst.Files(false)); n != 30 {
		t.Fatalf("dest has %d, want 30", n)
	}
	// A share whose request reached Drive just as the run was cancelled
	// can be left behind, as with real Drive. It must still be in the share
	// record, which the next sync command clears before it runs.
	recorded := map[string]bool{}
	shares, err := e.db.Shares(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, sh := range shares {
		recorded[sh.FileID] = true
	}
	for _, f := range e.src.Files(false) {
		if len(f.Perms) != 0 && !recorded[f.ID] {
			t.Errorf("%s still shared after cancel, and not recorded for removal", f.Name)
		}
	}
}

func TestDailyQuotaStops(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed()
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/copy") {
			return http.StatusForbidden, "dailyLimitExceeded"
		}
		return 0, ""
	})
	if _, err := e.sy.Run(ctx); !errors.Is(err, ErrDailyQuota) {
		t.Fatalf("err %v", err)
	}
	if _, err := e.db.Cursor(ctx, state.Drive); !errors.Is(err, state.ErrNotFound) {
		t.Error("cursor saved after an incomplete run")
	}
	e.dst.SetFault(nil)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(e.dstPaths()); n != 8 {
		t.Fatalf("dest %v", e.dstPaths())
	}
}

func TestLeftoverShareIsRecorded(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	id := e.src.AddFile(&fakedrive.File{Name: "x.txt", Content: "x"})
	e.src.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete {
			return http.StatusInternalServerError, "backendError"
		}
		return 0, ""
	})
	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	shares, _ := e.db.Shares(ctx)
	if sum.Copied != 1 || sum.SharesLeft != 1 || len(shares) != 1 || shares[0].FileID != id || shares[0].PermID == "" {
		t.Fatalf("sum %+v shares %+v", sum, shares)
	}
}

func TestShareRecordedBeforeItIsMade(t *testing.T) {
	// A crash right after Drive grants the share (simulated by losing the
	// permission ID) still leaves a record the next start can act on.
	e := setup(t)
	ctx := context.Background()
	id := e.src.AddFile(&fakedrive.File{Name: "x.txt", Content: "x"})
	e.src.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete {
			return http.StatusInternalServerError, "backendError"
		}
		return 0, ""
	})
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e.src.SetFault(nil)
	if err := e.db.ShareRemoved(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := e.db.IntendShare(ctx, id, "me@family.example"); err != nil {
		t.Fatal(err)
	}
	cp := &drivecopy.Copier{Src: e.sy.Src, Dst: e.sy.Dst, DstEmail: dstEmail, Shares: shareRecord{e.db, "me@family.example"}}
	if err := cp.RemoveShareTo(ctx, id); err != nil {
		t.Fatal(err)
	}
	if perms := e.src.Get(id).Perms; len(perms) != 0 {
		t.Errorf("share still in place: %+v", perms)
	}
	if shares, _ := e.db.Shares(ctx); len(shares) != 0 {
		t.Errorf("record not cleared: %+v", shares)
	}
}

func TestSourceEditIsCopiedOnTheNextFullRun(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	id := e.src.AddFile(&fakedrive.File{Name: "x.txt", Content: "v1", MD5: "md5-v1"})
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e.src.Edit(id, "v2")
	sum, err := e.sy.Run(ctx)
	if err != nil || sum.Updated != 1 {
		t.Fatalf("run %+v %v", sum, err)
	}
	var live []string
	for _, f := range e.dst.Files(false) {
		if f.Name == "x.txt" {
			live = append(live, f.Content)
		}
	}
	if len(live) != 1 || live[0] != "v2" {
		t.Errorf("destination x.txt contents %v, want [v2]", live)
	}
	// And it is not copied again after that.
	if sum, err := e.sy.Run(ctx); err != nil || sum.Updated != 0 || sum.Copied != 0 {
		t.Fatalf("third run %+v %v", sum, err)
	}
}

func TestMissingFolderDoesNotUseUpFileAttempts(t *testing.T) {
	e := setup(t)
	e.sy.Opt.MaxAttempts = 3
	ctx := context.Background()
	folder := e.src.AddFolder("A", "")
	file := e.src.AddFile(&fakedrive.File{Name: "a.txt", Content: "a", Parents: []string{folder}})
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPost && r.URL.Path == "/files" {
			return http.StatusBadRequest, "invalid"
		}
		return 0, ""
	})
	for range 2 {
		if _, err := e.sy.Run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if it, _ := e.db.Get(ctx, state.Drive, file); it == nil || it.Attempts != 0 {
		t.Fatalf("file in the missing folder used attempts: %+v", it)
	}
	e.dst.SetFault(nil)
	sum, err := e.sy.Run(ctx)
	if err != nil || sum.Copied != 1 {
		t.Fatalf("run after folder fixed %+v %v", sum, err)
	}
	if it, _ := e.db.Get(ctx, state.Drive, file); it == nil || it.Status != state.StatusDone {
		t.Fatalf("a.txt %+v", it)
	}
}

func TestEditDuringCopyEndsWithTheEdit(t *testing.T) {
	for _, tc := range []struct{ name, mime string }{
		{"x.txt", ""},
		{"Plan", "application/vnd.google-apps.document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			ctx := context.Background()
			id := e.src.AddFile(&fakedrive.File{Name: tc.name, MimeType: tc.mime, Content: "v1"})
			var once sync.Once
			e.dst.SetFault(func(r *http.Request) (int, string) {
				if strings.HasSuffix(r.URL.Path, "/copy") {
					once.Do(func() { e.src.Edit(id, "v2") })
				}
				return 0, ""
			})
			if sum, err := e.sy.Run(ctx); err != nil || sum.Copied != 1 {
				t.Fatalf("first run %+v %v", sum, err)
			}
			e.dst.SetFault(nil)
			// A Doc has no md5, so the next run copies it again; a file's
			// md5 shows its copy already has the edit.
			if sum, err := e.sy.Run(ctx); err != nil || sum.Copied != 0 {
				t.Fatalf("second run %+v %v", sum, err)
			}
			var live []string
			for _, f := range e.dst.Files(false) {
				if f.Name == tc.name {
					live = append(live, f.Content)
				}
			}
			if len(live) != 1 || live[0] != "v2" {
				t.Errorf("new account has %v, want [v2]", live)
			}
			if sum, err := e.sy.Run(ctx); err != nil || sum.Updated != 0 || sum.Copied != 0 {
				t.Fatalf("third run %+v %v", sum, err)
			}
		})
	}
}

func TestDocWithUnreadableRevisionsIsCopiedAgain(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.src.AddFile(&fakedrive.File{Name: "Plan", MimeType: "application/vnd.google-apps.document"})
	e.src.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/revisions") {
			return http.StatusForbidden, "insufficientFilePermissions"
		}
		return 0, ""
	})
	if sum, err := e.sy.Run(ctx); err != nil || sum.Copied != 1 {
		t.Fatalf("first run %+v %v", sum, err)
	}
	e.src.SetFault(nil)
	// Without a revision to compare, an edit mid-copy can't be ruled out,
	// so the next run copies the Doc again rather than risk missing one.
	if sum, err := e.sy.Run(ctx); err != nil || sum.Updated != 1 {
		t.Fatalf("second run %+v %v", sum, err)
	}
	if sum, err := e.sy.Run(ctx); err != nil || sum.Updated != 0 || sum.Copied != 0 {
		t.Fatalf("third run %+v %v", sum, err)
	}
}

func TestFirstErrSkipsCancellation(t *testing.T) {
	var e firstErr
	e.set(context.Canceled)
	e.set(fmt.Errorf("reading state: %w", context.Canceled))
	real := errors.New("saving record failed")
	e.set(real)
	e.set(errors.New("later"))
	if e.get() != real {
		t.Fatalf("got %v, want %v", e.get(), real)
	}
}

func TestStorageFullStopsWithAdvice(t *testing.T) {
	e := setup(t)
	e.seed()
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/copy") {
			return http.StatusForbidden, "storageQuotaExceeded"
		}
		return 0, ""
	})
	sum, err := e.sy.Run(context.Background())
	if !errors.Is(err, ErrStorageFull) || sum.Failed != 0 {
		t.Fatalf("err %v sum %+v", err, sum)
	}
}
