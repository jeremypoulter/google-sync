package drivesync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeremypoulter/google-sync/internal/drivecopy"
	"github.com/jeremypoulter/google-sync/internal/fakedrive"
	"github.com/jeremypoulter/google-sync/internal/state"
)

func (e *env) synced(t *testing.T) (map[string]string, *Summary) {
	t.Helper()
	ids := e.seed()
	sum, err := e.sy.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return ids, sum
}

func (e *env) run(t *testing.T) *Summary {
	t.Helper()
	sum, err := e.sy.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func (e *env) copyOf(t *testing.T, src string) *fakedrive.File {
	t.Helper()
	it, err := e.db.Get(context.Background(), state.Drive, src)
	if err != nil {
		t.Fatalf("%s not recorded: %v", src, err)
	}
	return e.dst.Get(it.DstID)
}

func TestIncrementalNothingChanged(t *testing.T) {
	e := setup(t)
	e.synced(t)
	copies := e.dst.Copies
	sum := e.run(t)
	if !sum.Incremental || sum.Copied != 0 || sum.Updated != 0 || sum.Folders != 0 || sum.Conflicts != 0 || e.dst.Copies != copies {
		t.Fatalf("%+v", sum)
	}
}

func TestIncrementalNewFilesAndFolders(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	d := e.src.AddFolder("D", ids["C"])
	e.src.AddFile(&fakedrive.File{Name: "d1.txt", Parents: []string{d}, Content: "d1"})
	e.src.AddFile(&fakedrive.File{Name: "a2.txt", Parents: []string{ids["A"]}, Content: "a2"})
	e.src.AddFile(&fakedrive.File{Name: "shortcut", MimeType: "application/vnd.google-apps.shortcut"})

	sum := e.run(t)
	if sum.Folders != 1 || sum.Copied != 2 || sum.Skipped != 1 {
		t.Fatalf("%+v", sum)
	}
	paths := e.dstPaths()
	for _, p := range []string{"A/B/C/D", "A/B/C/D/d1.txt", "A/a2.txt"} {
		if !slices.Contains(paths, p) {
			t.Errorf("missing %s in %v", p, paths)
		}
	}
}

func TestIncrementalEditOnlySourceRecopies(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	old := e.copyOf(t, ids["b1"])
	e.src.Edit(ids["b1"], "b1 v2")

	sum := e.run(t)
	if sum.Updated != 1 || sum.Conflicts != 0 {
		t.Fatalf("%+v", sum)
	}
	now := e.copyOf(t, ids["b1"])
	if now.ID == old.ID || now.Content != "b1 v2" || e.dst.Path(now.ID) != "A/B/b1.txt" {
		t.Fatalf("new copy %+v at %s", now, e.dst.Path(now.ID))
	}
	if !e.dst.Get(old.ID).Trashed {
		t.Error("old copy not moved to the trash")
	}
	// And it is quiet afterwards.
	if sum := e.run(t); sum.Updated != 0 || sum.Copied != 0 {
		t.Fatalf("after %+v", sum)
	}
}

func TestIncrementalEditBothSidesWarns(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	cp := e.copyOf(t, ids["b1"])
	e.dst.Edit(cp.ID, "edited in new")
	e.src.Edit(ids["b1"], "edited in old")

	sum := e.run(t)
	if sum.Conflicts != 1 || sum.Updated != 0 {
		t.Fatalf("%+v", sum)
	}
	if got := e.dst.Get(cp.ID); got.Content != "edited in new" || got.Trashed {
		t.Fatalf("copy overwritten: %+v", got)
	}
	ev, _ := e.db.Events(context.Background(), sum.RunID)
	if !slices.ContainsFunc(ev, func(x state.Event) bool { return x.Kind == state.EventConflict }) {
		t.Error("no conflict in report")
	}
}

func TestIncrementalRenameAndMoveMirrored(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	copies := e.dst.Copies
	e.src.Rename(ids["a1"], "a1-renamed.txt")
	e.src.Move(ids["top"], ids["C"])
	e.src.Rename(ids["B"], "B2")
	e.src.Move(ids["C"], "")

	sum := e.run(t)
	if sum.Copied != 0 || e.dst.Copies != copies {
		t.Fatalf("rename/move should not copy: %+v", sum)
	}
	want := []string{"A", "A/B2", "A/B2/Plan", "A/B2/b1.txt", "A/a1-renamed.txt", "C", "C/c1.txt", "C/top.txt"}
	if got := e.dstPaths(); !slices.Equal(got, want) {
		t.Fatalf("tree\n got %v\nwant %v", got, want)
	}
	// The renamed copy still counts as untouched, so a later edit re-copies.
	cp := e.copyOf(t, ids["a1"])
	if cp.Modified.Format("2006-01-02T15:04:05.999999999Z07:00") != cp.AppProps[drivecopy.PropSrcModified] {
		t.Errorf("copy no longer looks untouched: modified %v srcModified %s", cp.Modified, cp.AppProps[drivecopy.PropSrcModified])
	}
	e.src.Edit(ids["a1"], "v2")
	if sum := e.run(t); sum.Updated != 1 || sum.Conflicts != 0 {
		t.Fatalf("edit after rename %+v", sum)
	}
}

func TestIncrementalDeletionsNotMirrored(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	before := e.dstPaths()
	e.src.Trash(ids["c1"])
	e.src.Trash(ids["top"])

	sum := e.run(t)
	if sum.DeletedAtSource != 2 {
		t.Fatalf("%+v", sum)
	}
	if got := e.dstPaths(); !slices.Equal(got, before) {
		t.Fatalf("destination changed:\n%v\n%v", before, got)
	}
}

func TestIncrementalCopyDeletedInNewAccountLeftAlone(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	cp := e.copyOf(t, ids["top"])
	e.dst.Trash(cp.ID)
	e.src.Edit(ids["top"], "v2")

	sum := e.run(t)
	if sum.DeletedAtDest != 1 || sum.Copied != 0 || sum.Updated != 0 {
		t.Fatalf("%+v", sum)
	}
	if slices.Contains(e.dstPaths(), "top.txt") {
		t.Fatal("re-copied a copy the person deleted")
	}
	e.src.Edit(ids["top"], "v3")
	if sum := e.run(t); sum.DeletedAtDest != 0 || sum.Copied != 0 {
		t.Fatalf("reported again: %+v", sum)
	}
}

func TestIncrementalOwnershipAndSharedFilesIgnored(t *testing.T) {
	e := setup(t)
	e.synced(t)
	e.src.AddFile(&fakedrive.File{Name: "shared with me", NotOwned: true, Content: "x"})
	if sum := e.run(t); sum.Copied != 0 {
		t.Fatalf("%+v", sum)
	}
}

func TestIncrementalFolderFailureCarriesOn(t *testing.T) {
	e := setup(t)
	e.sy.Opt.MaxAttempts = 3
	ids, _ := e.synced(t)
	d := e.src.AddFolder("D", ids["C"])
	sub := e.src.AddFolder("E", d)
	inD := e.src.AddFile(&fakedrive.File{Name: "d1.txt", Parents: []string{d}, Content: "d1"})
	inE := e.src.AddFile(&fakedrive.File{Name: "e1.txt", Parents: []string{sub}, Content: "e1"})
	e.src.AddFile(&fakedrive.File{Name: "a2.txt", Parents: []string{ids["A"]}, Content: "a2"})
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPost && r.URL.Path == "/files" {
			return http.StatusBadRequest, "invalid"
		}
		return 0, ""
	})
	// The files in D and E are not failures of their own, so they must
	// not use up attempts while the folder fails.
	for range 2 {
		sum := e.run(t)
		if sum.Copied > 1 {
			t.Fatalf("%+v", sum)
		}
	}
	if !slices.Contains(e.dstPaths(), "A/a2.txt") {
		t.Fatalf("a2.txt not copied despite the folder failure: %v", e.dstPaths())
	}
	ctx := context.Background()
	for _, id := range []string{inD, inE} {
		if it, _ := e.db.Get(ctx, state.Drive, id); it == nil || it.Attempts != 0 {
			t.Fatalf("file in a missing folder used attempts: %+v", it)
		}
	}
	e.dst.SetFault(nil)
	sum := e.run(t)
	if sum.Folders != 2 || sum.Copied != 2 {
		t.Fatalf("after the fault %+v", sum)
	}
	paths := e.dstPaths()
	for _, p := range []string{"A/B/C/D/d1.txt", "A/B/C/D/E/e1.txt"} {
		if !slices.Contains(paths, p) {
			t.Errorf("missing %s in %v", p, paths)
		}
	}
}

func TestIncrementalFolderDeletedInNewAccountIsMadeOnce(t *testing.T) {
	e := setup(t)
	e.sy.Opt.Workers = 4
	ids, _ := e.synced(t)
	e.dst.Trash(e.copyOf(t, ids["B"]).ID)
	// Only the new files are in the change log, not B itself.
	for i := range 6 {
		e.src.AddFile(&fakedrive.File{Name: fmt.Sprintf("n%d.txt", i), Parents: []string{ids["B"]}, Content: "n"})
	}
	sum := e.run(t)
	if sum.Copied != 6 || sum.Folders != 1 {
		t.Fatalf("%+v", sum)
	}
	var bs int
	for _, f := range e.dst.Files(false) {
		if f.Name == "B" {
			bs++
		}
	}
	if bs != 1 {
		t.Fatalf("%d live copies of folder B, want 1: %v", bs, e.dstPaths())
	}
	for i := range 6 {
		if p := fmt.Sprintf("A/B/n%d.txt", i); !slices.Contains(e.dstPaths(), p) {
			t.Errorf("missing %s in %v", p, e.dstPaths())
		}
	}
}

func TestIncrementalSourceDeletionReportedOnce(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	e.src.Trash(ids["a1"])
	if sum := e.run(t); sum.DeletedAtSource != 1 {
		t.Fatalf("%+v", sum)
	}
	// Read the same change again, as after a run that stopped part way.
	if err := e.db.SetCursor(context.Background(), state.Drive, "1"); err != nil {
		t.Fatal(err)
	}
	if sum := e.run(t); sum.DeletedAtSource != 0 {
		t.Fatalf("reported again: %+v", sum)
	}
}

func TestIncrementalRenameMirroredAfterCopyEdited(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	cp := e.copyOf(t, ids["b1"])
	e.dst.Edit(cp.ID, "edited in new")
	e.src.Rename(ids["b1"], "b1-renamed.txt")

	sum := e.run(t)
	if sum.Conflicts != 0 || sum.Updated != 1 {
		t.Fatalf("%+v", sum)
	}
	got := e.dst.Get(cp.ID)
	if got.Name != "b1-renamed.txt" || got.Content != "edited in new" || got.Trashed {
		t.Fatalf("copy %+v", got)
	}
	// The copy still counts as edited: a later source edit is a conflict.
	e.src.Edit(ids["b1"], "edited in old")
	if sum := e.run(t); sum.Conflicts != 1 || sum.Updated != 0 {
		t.Fatalf("after source edit %+v", sum)
	}
	if got := e.dst.Get(cp.ID); got.Content != "edited in new" || got.Trashed {
		t.Fatalf("copy overwritten: %+v", got)
	}
}

func TestIncrementalCopyEditedDuringMoveStillCounts(t *testing.T) {
	for _, tc := range []struct{ name, key string }{{"file", "b1"}, {"Doc", "plan"}} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			ids, _ := e.synced(t)
			cp := e.copyOf(t, ids[tc.key])
			// A move keeps the source's modifiedTime, so even a Doc is
			// moved in place rather than copied again.
			e.src.Move(ids[tc.key], ids["A"])
			var once sync.Once
			e.dst.SetFault(func(r *http.Request) (int, string) {
				if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/"+cp.ID) {
					// The person edits the copy after we read it.
					once.Do(func() { e.dst.EditLocked(cp.ID, "edited in new") })
				}
				return 0, ""
			})
			e.run(t)
			e.dst.SetFault(nil)
			if got := e.dst.Get(cp.ID); got.Trashed || !slices.Contains(got.Parents, e.copyOf(t, ids["A"]).ID) {
				t.Fatalf("move not mirrored: %+v", got)
			}
			e.src.Edit(ids[tc.key], "edited in old")
			if sum := e.run(t); sum.Conflicts != 1 || sum.Updated != 0 {
				t.Fatalf("after source edit %+v", sum)
			}
			if got := e.dst.Get(cp.ID); got.Content != "edited in new" || got.Trashed {
				t.Fatalf("copy overwritten: %+v", got)
			}
		})
	}
}

func TestIncrementalCopyDeletedDuringSyncIsNotCopiedAgain(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	cp := e.copyOf(t, ids["b1"])
	e.src.Edit(ids["b1"], "edited in old")
	var once sync.Once
	e.dst.SetFault(func(r *http.Request) (int, string) {
		// The person trashes the copy just before the copier looks for it.
		if r.Method == http.MethodGet && r.URL.Path == "/files" && strings.Contains(r.URL.Query().Get("q"), ids["b1"]) {
			once.Do(func() { e.dst.TrashLocked(cp.ID) })
		}
		return 0, ""
	})
	sum := e.run(t)
	if sum.DeletedAtDest != 1 || sum.Copied != 0 || sum.Updated != 0 {
		t.Fatalf("%+v", sum)
	}
	for _, f := range e.dst.Files(false) {
		if f.Name == "b1.txt" {
			t.Fatalf("copied again after the person deleted it: %+v", f)
		}
	}
}

func TestIncrementalUnreadableParentDoesNotUseAttempts(t *testing.T) {
	e := setup(t)
	e.sy.Opt.MaxAttempts = 2
	ids, _ := e.synced(t)
	cDst := e.copyOf(t, ids["C"]).ID
	e.src.Edit(ids["c1"], "c1 v2")
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet && r.URL.Path == "/files/"+cDst {
			return http.StatusBadRequest, "invalid"
		}
		return 0, ""
	})
	for range 3 {
		if sum := e.run(t); sum.Updated != 0 {
			t.Fatalf("%+v", sum)
		}
	}
	it, err := e.db.Get(context.Background(), state.Drive, ids["c1"])
	if err != nil || it.Attempts != 0 {
		t.Fatalf("file under an unreadable folder used attempts: %+v %v", it, err)
	}
	if it, _ := e.db.Get(context.Background(), state.Drive, ids["C"]); it == nil || it.Status != state.StatusDone {
		t.Fatalf("folder lost its copy: %+v", it)
	}
	e.dst.SetFault(nil)
	if sum := e.run(t); sum.Updated != 1 {
		t.Fatalf("after the fault %+v", sum)
	}
	if got := e.copyOf(t, ids["c1"]).Content; got != "c1 v2" {
		t.Fatalf("copy has %q", got)
	}
}

func TestIncrementalSourceRevertedAfterEditDuringCopy(t *testing.T) {
	e := setup(t)
	id := e.src.AddFile(&fakedrive.File{Name: "x.txt", Content: "v1"})
	var once sync.Once
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/copy") {
			once.Do(func() { e.src.Edit(id, "v2") })
		}
		return 0, ""
	})
	if sum := e.run(t); sum.Copied != 1 {
		t.Fatalf("first run %+v", sum)
	}
	e.dst.SetFault(nil)
	if got := e.copyOf(t, id).Content; got != "v2" {
		t.Fatalf("fixture: copy has %q, want v2", got)
	}
	e.src.Edit(id, "v1") // back to the bytes it had when the copy began
	e.run(t)
	if got := e.copyOf(t, id).Content; got != "v1" {
		t.Fatalf("copy has %q after the source went back to v1", got)
	}
}

func TestIncrementalKnownCopyDeletedWhileOlderCopyLive(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	known := e.copyOf(t, ids["b1"])
	// An older copy whose trashing failed in an earlier run, still tagged.
	older := e.dst.AddFile(&fakedrive.File{Name: "b1.txt", Content: "b1 older", Parents: known.Parents,
		AppProps: map[string]string{drivecopy.PropSrcID: ids["b1"], drivecopy.PropSrcModified: known.AppProps[drivecopy.PropSrcModified]},
		Modified: known.Modified})
	e.src.Edit(ids["b1"], "edited in old")
	var once sync.Once
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet && r.URL.Path == "/files" && strings.Contains(r.URL.Query().Get("q"), ids["b1"]) {
			once.Do(func() { e.dst.TrashLocked(known.ID) })
		}
		return 0, ""
	})
	sum := e.run(t)
	if sum.DeletedAtDest != 1 || sum.Copied != 0 || sum.Updated != 0 {
		t.Fatalf("%+v", sum)
	}
	if f := e.dst.Get(older); f.Trashed || f.Content != "b1 older" {
		t.Fatalf("older copy was replaced: %+v", f)
	}
	for _, f := range e.dst.Files(false) {
		if f.Name == "b1.txt" && f.ID != older {
			t.Fatalf("copied again after the person deleted it: %+v", f)
		}
	}
}

func TestIncrementalEditMarkSurvivesFailedFollowUp(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	cp := e.copyOf(t, ids["b1"])
	e.src.Move(ids["b1"], ids["A"])
	patches := 0
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/"+cp.ID) {
			patches++
			if patches == 1 {
				e.dst.EditLocked(cp.ID, "edited in new") // after we read it
				return 0, ""
			}
			return http.StatusBadRequest, "invalid" // any later update fails
		}
		return 0, ""
	})
	e.run(t)
	e.dst.SetFault(nil)
	e.src.Edit(ids["b1"], "edited in old")
	e.run(t)
	if got := e.dst.Get(cp.ID); got.Content != "edited in new" || got.Trashed {
		t.Fatalf("edit made in the new account was overwritten: %+v", got)
	}
}

func TestIncrementalFailedCleanRecordIsRetried(t *testing.T) {
	e := setup(t)
	e.sy.Opt.MaxAttempts = 3
	ids, _ := e.synced(t)
	cp := e.copyOf(t, ids["b1"])
	e.src.Move(ids["b1"], ids["A"])
	patches := 0
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/"+cp.ID) {
			if patches++; patches == 2 {
				return http.StatusBadRequest, "invalid"
			}
		}
		return 0, ""
	})
	e.run(t)
	e.dst.SetFault(nil)
	e.run(t) // tries the item again and records the copy as up to date
	if got := e.dst.Get(cp.ID).AppProps[drivecopy.PropSrcModified]; strings.HasPrefix(got, pendingMark) {
		t.Fatalf("copy still marked as edited: %q", got)
	}
	e.src.Edit(ids["b1"], "edited in old")
	if sum := e.run(t); sum.Updated != 1 || sum.Conflicts != 0 {
		t.Fatalf("source edit not copied: %+v", sum)
	}
}

func TestIncrementalSourceRevertedAfterFailedChecksumRecord(t *testing.T) {
	e := setup(t)
	id := e.src.AddFile(&fakedrive.File{Name: "x.txt", Content: "v1"})
	var once sync.Once
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/copy") {
			once.Do(func() { e.src.Edit(id, "v2") })
		}
		if r.Method == http.MethodPatch {
			return http.StatusBadRequest, "invalid"
		}
		return 0, ""
	})
	if sum := e.run(t); sum.Copied != 1 {
		t.Fatalf("first run %+v", sum)
	}
	e.dst.SetFault(nil)
	e.src.Edit(id, "v1")
	e.run(t)
	if got := e.copyOf(t, id).Content; got != "v1" {
		t.Fatalf("copy has %q after the source went back to v1", got)
	}
}

// TestIncrementalEditJustBeforeCleanRecordStillCounts edits the copy right
// before each update that records it as up to date: the edit must survive
// a later source edit, also when marking it the first time fails.
func TestIncrementalEditJustBeforeCleanRecordStillCounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		// fault answers the n-th update to the copy (from 1); edit makes the
		// person's edit land just before it.
		fault func(n int) (edit bool, fail bool)
		runs  int
	}{
		{"place", func(n int) (bool, bool) { return n == 2, false }, 1},
		{"settlePending", func(n int) (bool, bool) { return n == 3, n == 2 }, 2},
		{"mark fails", func(n int) (bool, bool) { return n == 2, n == 3 }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			e.sy.Opt.MaxAttempts = 5
			ids, _ := e.synced(t)
			cp := e.copyOf(t, ids["b1"])
			e.src.Move(ids["b1"], ids["A"])
			n := 0
			e.dst.SetFault(func(r *http.Request) (int, string) {
				if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/"+cp.ID) {
					n++
					edit, fail := tc.fault(n)
					if edit {
						e.dst.EditLocked(cp.ID, "edited in new")
					}
					if fail {
						return http.StatusBadRequest, "invalid"
					}
				}
				return 0, ""
			})
			for range tc.runs {
				e.run(t)
			}
			e.dst.SetFault(nil)
			e.src.Edit(ids["b1"], "edited in old")
			e.run(t)
			e.run(t)
			if got := e.dst.Get(cp.ID); got.Content != "edited in new" || got.Trashed {
				t.Fatalf("edit made in the new account was overwritten: %+v", got)
			}
		})
	}
}

func TestIncrementalEditBeforeCleanRecordWithLostAnswerStillCounts(t *testing.T) {
	e := setup(t)
	e.sy.Opt.MaxAttempts = 5
	ids, _ := e.synced(t)
	cp := e.copyOf(t, ids["b1"])
	e.src.Move(ids["b1"], ids["A"])
	n := 0
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/"+cp.ID) {
			if n++; n == 2 {
				// The person edits the copy just before our clean-record
				// update, which Drive applies but whose answer is lost.
				e.dst.EditLocked(cp.ID, "edited in new")
				return http.StatusBadRequest, fakedrive.ApplyThenFail
			}
		}
		return 0, ""
	})
	e.run(t)
	e.dst.SetFault(nil)
	if got := e.dst.Get(cp.ID); got.Modified.Format(time.RFC3339Nano) != got.AppProps[drivecopy.PropSrcModified] {
		t.Fatalf("fixture: the lost update should have made the copy look untouched: %+v", got)
	}
	e.src.Edit(ids["b1"], "edited in old")
	e.run(t)
	e.run(t)
	if got := e.dst.Get(cp.ID); got.Content != "edited in new" || got.Trashed {
		t.Fatalf("edit made in the new account was overwritten: %+v", got)
	}
}

func TestIncrementalStorageFullStopsWithAdvice(t *testing.T) {
	for _, tc := range []struct{ name, path, method string }{
		{"file copy", "/copy", http.MethodPost},
		{"folder create", "/files", http.MethodPost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			ids, _ := e.synced(t)
			d := e.src.AddFolder("D", ids["A"])
			e.src.AddFile(&fakedrive.File{Name: "d1.txt", Parents: []string{d}, Content: "d1"})
			e.src.AddFile(&fakedrive.File{Name: "a2.txt", Parents: []string{ids["A"]}, Content: "a2"})
			e.dst.SetFault(func(r *http.Request) (int, string) {
				if r.Method == tc.method && strings.HasSuffix(r.URL.Path, tc.path) {
					return http.StatusForbidden, "storageQuotaExceeded"
				}
				return 0, ""
			})
			sum, err := e.sy.Run(context.Background())
			if !errors.Is(err, ErrStorageFull) || sum.Failed != 0 {
				t.Fatalf("err %v sum %+v", err, sum)
			}
			run, _ := e.db.LastRun(context.Background(), state.Drive)
			if run.Outcome != state.OutcomeInterrupted {
				t.Errorf("outcome %q", run.Outcome)
			}
		})
	}
}

func TestIncrementalStorageFullOnMoveStops(t *testing.T) {
	e := setup(t)
	ids, _ := e.synced(t)
	e.src.Move(ids["b1"], ids["A"])
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if r.Method == http.MethodPatch {
			return http.StatusForbidden, "storageQuotaExceeded"
		}
		return 0, ""
	})
	sum, err := e.sy.Run(context.Background())
	if !errors.Is(err, ErrStorageFull) || sum.Failed != 0 {
		t.Fatalf("err %v sum %+v", err, sum)
	}
	if it, _ := e.db.Get(context.Background(), state.Drive, ids["b1"]); it == nil || it.Attempts != 0 {
		t.Fatalf("storage stop used an attempt: %+v", it)
	}
}
