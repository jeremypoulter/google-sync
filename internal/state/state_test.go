package state

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T) (*DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, dir
}

func TestItemsRoundTripAndSurviveReopen(t *testing.T) {
	ctx := context.Background()
	db, dir := open(t)

	if _, err := db.Get(ctx, Drive, "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get on empty: %v, want ErrNotFound", err)
	}
	want := Item{Service: Drive, SrcID: "a", DstID: "A", SrcVersion: "v1", DstVersion: "d1", Status: StatusDone}
	if err := db.Put(ctx, want); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db2.Close() }()
	got, err := db2.Get(ctx, Drive, "a")
	if err != nil {
		t.Fatal(err)
	}
	if got.DstID != "A" || got.SrcVersion != "v1" || got.DstVersion != "d1" || got.Status != StatusDone {
		t.Fatalf("got %+v", got)
	}
	if got.Updated.IsZero() {
		t.Error("Updated not set")
	}
	// Same ID in another service is a different item.
	if _, err := db2.Get(ctx, Gmail, "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Gmail a: %v, want ErrNotFound", err)
	}
}

func TestFailCountsAttemptsAndKeepsMapping(t *testing.T) {
	ctx := context.Background()
	db, _ := open(t)

	if err := db.Put(ctx, Item{Service: Drive, SrcID: "a", DstID: "A", Status: StatusDone}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		n, err := db.Fail(ctx, Drive, "a", errors.New("boom"))
		if err != nil {
			t.Fatal(err)
		}
		if n != i {
			t.Fatalf("attempt %d reported %d", i, n)
		}
	}
	got, _ := db.Get(ctx, Drive, "a")
	if got.Status != StatusFailed || got.DstID != "A" || got.LastError != "boom" || got.Attempts != 3 {
		t.Fatalf("got %+v", got)
	}
	if _, err := db.Fail(ctx, Drive, "b", nil); err != nil {
		t.Fatal(err)
	}

	all, err := db.Failed(ctx, Drive, 0)
	if err != nil || len(all) != 2 {
		t.Fatalf("Failed(0) = %v, %v", all, err)
	}
	few, err := db.Failed(ctx, Drive, 3)
	if err != nil || len(few) != 1 || few[0].SrcID != "b" {
		t.Fatalf("Failed(3) = %+v, %v", few, err)
	}

	// Success resets attempts.
	if err := db.Put(ctx, Item{Service: Drive, SrcID: "a", DstID: "A", Status: StatusDone}); err != nil {
		t.Fatal(err)
	}
	got, _ = db.Get(ctx, Drive, "a")
	if got.Attempts != 0 || got.LastError != "" {
		t.Fatalf("after success: %+v", got)
	}

	counts, err := db.Counts(ctx, Drive)
	if err != nil {
		t.Fatal(err)
	}
	if counts[StatusDone] != 1 || counts[StatusFailed] != 1 {
		t.Fatalf("counts %v", counts)
	}
}

func TestPutNeedsStatus(t *testing.T) {
	db, _ := open(t)
	if err := db.Put(context.Background(), Item{Service: Drive, SrcID: "a"}); err == nil {
		t.Fatal("want error for empty status")
	}
}

func TestCursors(t *testing.T) {
	ctx := context.Background()
	db, _ := open(t)
	if _, err := db.Cursor(ctx, Gmail); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	for _, v := range []string{"100", "200"} {
		if err := db.SetCursor(ctx, Gmail, v); err != nil {
			t.Fatal(err)
		}
	}
	if v, err := db.Cursor(ctx, Gmail); err != nil || v != "200" {
		t.Fatalf("Cursor = %q, %v", v, err)
	}
	if err := db.ClearCursor(ctx, Gmail); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Cursor(ctx, Gmail); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after clear: %v", err)
	}
}

func TestRunsAndEvents(t *testing.T) {
	ctx := context.Background()
	db, _ := open(t)
	clock := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	db.now = func() time.Time { clock = clock.Add(time.Second); return clock }

	if _, err := db.LastRun(ctx, Drive); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LastRun on empty: %v", err)
	}
	id, err := db.StartRun(ctx, Drive)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []Event{
		{Kind: EventCopied, SrcID: "a", Name: "A.doc"},
		{Kind: EventCopied, SrcID: "b"},
		{Kind: EventUpdated, SrcID: "c"},
		{Kind: EventConflict, SrcID: "d", Detail: "both edited"},
		{Kind: EventFailed, SrcID: "e", Detail: "403"},
		{Kind: EventSkipped, SrcID: "f"},
		{Kind: EventDeleted, SrcID: "g"},
	} {
		if err := db.AddEvent(ctx, id, e); err != nil {
			t.Fatal(err)
		}
	}
	r, err := db.GetRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Ended.IsZero() || r.Outcome != OutcomeRunning {
		t.Fatalf("running run: %+v", r)
	}
	if err := db.EndRun(ctx, id, OutcomeCompleted); err != nil {
		t.Fatal(err)
	}
	r, err = db.LastRun(ctx, Drive)
	if err != nil {
		t.Fatal(err)
	}
	want := RunCounts{Copied: 2, Updated: 1, Skipped: 1, Failed: 1, Conflicts: 1}
	if r.ID != id || r.Counts != want || r.Outcome != OutcomeCompleted || !r.Ended.After(r.Started) {
		t.Fatalf("run %+v, want counts %+v", r, want)
	}
	ev, err := db.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != 7 || ev[0].Name != "A.doc" || ev[3].Detail != "both edited" || ev[6].Kind != EventDeleted {
		t.Fatalf("events %+v", ev)
	}
}

func TestRefusesNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	db, err := OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if _, err := OpenPath(path); err == nil {
		t.Fatal("want error opening a newer schema")
	}
}

func TestBindAccounts(t *testing.T) {
	ctx := context.Background()
	db, _ := open(t)
	if err := db.BindAccounts(ctx, "Old@Family.example", "new@gmail.com"); err != nil {
		t.Fatal(err)
	}
	if err := db.BindAccounts(ctx, "old@family.example", "NEW@gmail.com"); err != nil {
		t.Fatalf("same pair, other case: %v", err)
	}
	err := db.BindAccounts(ctx, "old@family.example", "other@gmail.com")
	var other *ErrOtherAccounts
	if !errors.As(err, &other) || other.WasNew != "new@gmail.com" {
		t.Fatalf("err %v", err)
	}
}

func TestShareLifecycle(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if err := db.IntendShare(ctx, id, "old@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.ShareGranted(ctx, "a", "perm1"); err != nil {
		t.Fatal(err)
	}
	if err := db.ShareRemoved(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	got, err := db.Shares(ctx)
	if err != nil || len(got) != 1 || got[0] != (Share{FileID: "a", PermID: "perm1", SrcEmail: "old@example.com"}) {
		t.Fatalf("shares %+v %v", got, err)
	}
}

func TestHasItems(t *testing.T) {
	db, _ := open(t)
	ctx := context.Background()
	if has, err := db.HasItems(ctx, Drive); err != nil || has {
		t.Fatalf("empty: %v %v", has, err)
	}
	if _, err := db.Fail(ctx, Drive, "f1", errors.New("x")); err != nil {
		t.Fatal(err)
	}
	if has, err := db.HasItems(ctx, Drive); err != nil || !has {
		t.Fatalf("after a failure: %v %v", has, err)
	}
	if has, _ := db.HasItems(ctx, Gmail); has {
		t.Fatal("other service counted")
	}
}
