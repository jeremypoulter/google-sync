package gmailsync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jeremypoulter/google-sync/internal/fakegmail"
	"github.com/jeremypoulter/google-sync/internal/state"
)

type env struct {
	src, dst *fakegmail.Server
	db       *state.DB
	sy       *Syncer
}

func setup(t *testing.T) *env {
	t.Helper()
	src, srcSvc := fakegmail.New(t)
	dst, dstSvc := fakegmail.New(t)
	db, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	src.PageSize = 7 // force several list pages
	return &env{src: src, dst: dst, db: db,
		sy: &Syncer{Src: srcSvc, Dst: dstSvc, DB: db, Opt: Options{Workers: 3, LabelPrefix: "Old/"}}}
}

// settle waits for requests a cancelled run left in flight, so they cannot
// land in the middle of the next run.
func (e *env) settle(t *testing.T) {
	t.Helper()
	e.src.Settle(t)
	e.dst.Settle(t)
}

func (e *env) seed(n int) {
	receipts := e.src.AddLabel("Receipts")
	for i := range n {
		labels := []string{"INBOX"}
		if i%3 == 0 {
			labels = append(labels, receipts)
		}
		e.src.Add(fakegmail.Raw(fmt.Sprintf("msg%d@example", i), fmt.Sprintf("S%d", i)), labels...)
	}
}

func TestFullSyncCopiesEverythingOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(30)
	e.src.Add(fakegmail.Raw("spam@example", "spam"), "SPAM")
	e.src.Add(fakegmail.Raw("draft@example", "draft"), "DRAFT")

	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Listed != 30 || sum.Copied != 30 || sum.Already != 0 || sum.Failed != 0 {
		t.Fatalf("first run %+v", sum)
	}
	msgs := e.dst.Messages()
	if len(msgs) != 30 {
		t.Fatalf("destination has %d messages", len(msgs))
	}
	withLabel := 0
	for _, m := range msgs {
		for _, l := range m.Labels {
			if e.dst.LabelName(l) == "Old/Receipts" {
				withLabel++
			}
		}
	}
	if withLabel != 10 {
		t.Errorf("%d messages carry Old/Receipts, want 10", withLabel)
	}
	if c, err := e.db.Cursor(ctx, state.Gmail); err != nil || c == "" {
		t.Errorf("cursor not saved: %q %v", c, err)
	}
	run, _ := e.db.LastRun(ctx, state.Gmail)
	if run.Outcome != state.OutcomeCompleted || run.Counts.Copied != 30 {
		t.Errorf("run %+v", run)
	}

	// Second run reads the history: nothing changed, nothing to do.
	sum, err = e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Incremental || sum.Copied != 0 || sum.Listed != 0 || len(e.dst.Messages()) != 30 {
		t.Fatalf("second run %+v, dest %d", sum, len(e.dst.Messages()))
	}
}

func TestIncludeSpamTrash(t *testing.T) {
	e := setup(t)
	e.seed(2)
	e.src.Add(fakegmail.Raw("spam@example", "spam"), "SPAM")
	e.sy.Opt.IncludeSpamTrash = true
	sum, err := e.sy.Run(context.Background())
	if err != nil || sum.Copied != 3 {
		t.Fatalf("%+v %v", sum, err)
	}
}

func TestLostStateDoesNotDuplicate(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(10)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	// A fresh state file, as if the profile's state.db were deleted.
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
	if sum.Copied != 0 || sum.Already != 10 || len(e.dst.Messages()) != 10 {
		t.Fatalf("after state loss %+v, dest %d", sum, len(e.dst.Messages()))
	}
}

func TestFailuresAreRecordedAndRetried(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(10)
	var imports atomic.Int32
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/import") && imports.Add(1)%4 == 0 {
			return http.StatusBadRequest, "invalidArgument"
		}
		return 0, ""
	})
	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Failed == 0 || sum.Copied+sum.Failed != 10 {
		t.Fatalf("first run %+v", sum)
	}
	failed, _ := e.db.Failed(ctx, state.Gmail, 0)
	if len(failed) != sum.Failed || failed[0].LastError == "" {
		t.Fatalf("failed items %+v", failed)
	}

	e.dst.SetFault(nil)
	sum2, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum2.Copied != sum.Failed || sum2.Failed != 0 || len(e.dst.Messages()) != 10 {
		t.Fatalf("retry run %+v, dest %d", sum2, len(e.dst.Messages()))
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(1)
	e.sy.Opt.MaxAttempts = 2
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/import") {
			return http.StatusBadRequest, "invalidArgument"
		}
		return 0, ""
	})
	for i, want := range []Summary{{Failed: 1}, {Failed: 1, GaveUp: 1}, {GaveUp: 1}} {
		sum, err := e.sy.Run(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if sum.Failed != want.Failed || sum.GaveUp != want.GaveUp {
			t.Fatalf("run %d: %+v, want failed %d gaveUp %d", i+1, sum, want.Failed, want.GaveUp)
		}
	}
}

func TestDailyQuotaStopsCleanly(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(10)
	var imports atomic.Int32
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/import") && imports.Add(1) > 3 {
			return http.StatusForbidden, "dailyLimitExceeded"
		}
		return 0, ""
	})
	sum, err := e.sy.Run(ctx)
	if !errors.Is(err, ErrDailyQuota) {
		t.Fatalf("err %v", err)
	}
	if sum.Failed != 0 {
		t.Errorf("quota stop should not mark items failed: %+v", sum)
	}
	if _, err := e.db.Cursor(ctx, state.Gmail); !errors.Is(err, state.ErrNotFound) {
		t.Error("cursor must not be saved after an incomplete run")
	}
	run, _ := e.db.LastRun(ctx, state.Gmail)
	if run.Outcome != state.OutcomeInterrupted {
		t.Errorf("outcome %q", run.Outcome)
	}

	e.dst.SetFault(nil)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(e.dst.Messages()); n != 10 {
		t.Fatalf("after resume dest has %d", n)
	}
}

func TestCancelThenResume(t *testing.T) {
	e := setup(t)
	e.seed(40)
	ctx, cancel := context.WithCancel(context.Background())
	e.sy.Progress = func(p Progress) {
		if p.Copied >= 5 {
			cancel()
		}
	}
	_, err := e.sy.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	run, _ := e.db.LastRun(context.Background(), state.Gmail)
	if run.Outcome != state.OutcomeInterrupted {
		t.Errorf("outcome %q", run.Outcome)
	}
	e.sy.Progress = nil
	e.settle(t)
	if _, err := e.sy.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(e.dst.Messages()); n != 40 {
		t.Fatalf("dest has %d, want 40 with no duplicates", n)
	}
}

func TestMessageWithoutMessageIDCopiedOnce(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.src.Add(fakegmail.Raw("", "no id"), "INBOX")
	for range 2 {
		if _, err := e.sy.Run(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.dst.Messages()); n != 1 {
		t.Fatalf("dest has %d", n)
	}
}

func TestLabelVersionIsOrderIndependent(t *testing.T) {
	if LabelVersion([]string{"b", "a"}) != LabelVersion([]string{"a", "b"}) {
		t.Fatal("order matters")
	}
}

// copyOf returns the destination ID recorded for a source message.
func (e *env) copyOf(t *testing.T, srcID string) string {
	t.Helper()
	it, err := e.db.Get(context.Background(), state.Gmail, srcID)
	if err != nil {
		t.Fatalf("%s not recorded: %v", srcID, err)
	}
	return it.DstID
}

func (e *env) dstLabelNames(id string) []string {
	var out []string
	for _, l := range e.dst.Labels(id) {
		out = append(out, e.dst.LabelName(l))
	}
	slices.Sort(out)
	return out
}

func TestIncrementalCopiesNewMail(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(5)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e.src.Add(fakegmail.Raw("new1@example", "new1"), "INBOX")
	e.src.Add(fakegmail.Raw("new2@example", "new2"), "INBOX", "UNREAD")
	e.src.Add(fakegmail.Raw("draft@example", "draft"), "DRAFT")
	e.src.Add(fakegmail.Raw("spam@example", "spam"), "SPAM")

	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Incremental || sum.Copied != 2 || sum.Already != 0 {
		t.Fatalf("incremental run %+v", sum)
	}
	if n := len(e.dst.Messages()); n != 7 {
		t.Fatalf("dest has %d, want 7", n)
	}
	// And a third run has nothing to do.
	sum, err = e.sy.Run(ctx)
	if err != nil || sum.Copied != 0 || len(e.dst.Messages()) != 7 {
		t.Fatalf("third run %+v %v", sum, err)
	}
}

func TestIncrementalMirrorsLabelChanges(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	work := e.src.AddLabel("Work")
	a := e.src.Add(fakegmail.Raw("a@example", "a"), "INBOX", "UNREAD")
	b := e.src.Add(fakegmail.Raw("b@example", "b"), "INBOX", work)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	aDst, bDst := e.copyOf(t, a), e.copyOf(t, b)

	// A label the person adds in the new account must survive.
	mine := e.dst.AddLabel("Mine")
	e.dst.SetLabels(aDst, []string{mine}, nil)

	e.src.SetLabels(a, []string{work, "STARRED"}, []string{"UNREAD", "INBOX"}) // read, archived, starred, labelled
	e.src.SetLabels(b, nil, []string{work})

	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Updated != 2 || sum.Copied != 0 {
		t.Fatalf("run %+v", sum)
	}
	if got, want := e.dstLabelNames(aDst), []string{"Mine", "Old/Work", "STARRED"}; !slices.Equal(got, want) {
		t.Errorf("a labels %v, want %v", got, want)
	}
	if got, want := e.dstLabelNames(bDst), []string{"INBOX"}; !slices.Equal(got, want) {
		t.Errorf("b labels %v, want %v", got, want)
	}
	run, _ := e.db.LastRun(ctx, state.Gmail)
	if run.Counts.Updated != 2 {
		t.Errorf("run counts %+v", run.Counts)
	}
}

func TestDeletionsAreReportedNotMirrored(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	a := e.src.Add(fakegmail.Raw("a@example", "a"), "INBOX")
	b := e.src.Add(fakegmail.Raw("b@example", "b"), "INBOX")
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	bDst := e.copyOf(t, b)
	e.src.Delete(a)
	e.src.SetLabels(b, []string{"TRASH"}, []string{"INBOX"})

	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sum.DeletedAtSource != 2 {
		t.Fatalf("run %+v", sum)
	}
	if n := len(e.dst.Messages()); n != 2 {
		t.Fatalf("dest has %d, want both kept", n)
	}
	// Trash is not mirrored, but leaving the inbox is.
	if got := e.dstLabelNames(bDst); len(got) != 0 {
		t.Errorf("b labels %v, want none (archived, not trashed)", got)
	}
	ev, _ := e.db.Events(ctx, sum.RunID)
	kinds := map[string]int{}
	for _, x := range ev {
		kinds[x.Kind]++
	}
	if kinds[state.EventDeleted] != 2 {
		t.Errorf("events %+v", ev)
	}
}

func TestExpiredHistoryFallsBackToFullListing(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(5)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e.src.Add(fakegmail.Raw("late@example", "late"), "INBOX")
	e.src.ExpireHistory()

	sum, err := e.sy.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.HistoryExpired || sum.Incremental || sum.Copied != 1 || sum.Already != 5 {
		t.Fatalf("run %+v", sum)
	}
	// The cursor is fresh again, so the next run is incremental.
	e.src.Add(fakegmail.Raw("later@example", "later"), "INBOX")
	sum, err = e.sy.Run(ctx)
	if err != nil || !sum.Incremental || sum.Copied != 1 {
		t.Fatalf("next run %+v %v", sum, err)
	}
	if n := len(e.dst.Messages()); n != 7 {
		t.Fatalf("dest has %d", n)
	}
}

func TestIncrementalRetriesEarlierFailures(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(3)
	var once atomic.Bool
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/import") && once.CompareAndSwap(false, true) {
			return http.StatusBadRequest, "invalidArgument"
		}
		return 0, ""
	})
	sum, err := e.sy.Run(ctx)
	if err != nil || sum.Failed != 1 {
		t.Fatalf("first run %+v %v", sum, err)
	}
	sum, err = e.sy.Run(ctx)
	if err != nil || !sum.Incremental || sum.Copied != 1 || sum.Failed != 0 {
		t.Fatalf("second run %+v %v", sum, err)
	}
	if n := len(e.dst.Messages()); n != 3 {
		t.Fatalf("dest has %d", n)
	}
}

func TestInterruptedIncrementalRunRepeatsSafely(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(2)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		e.src.Add(fakegmail.Raw(fmt.Sprintf("n%d@example", i), "n"), "INBOX")
	}
	cctx, cancel := context.WithCancel(ctx)
	e.sy.Progress = func(p Progress) {
		if p.Copied >= 3 {
			cancel()
		}
	}
	if _, err := e.sy.Run(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	e.sy.Progress = nil
	e.settle(t)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(e.dst.Messages()); n != 22 {
		t.Fatalf("dest has %d, want 22", n)
	}
}

func TestOldSignInWithoutModifyScopeStillCopiesNewMail(t *testing.T) {
	e := setup(t)
	e.sy.Opt.Workers = 4
	ctx := context.Background()
	a := e.src.Add(fakegmail.Raw("a@example", "a"), "INBOX", "UNREAD")
	b := e.src.Add(fakegmail.Raw("b@example", "b"), "INBOX", "UNREAD")
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e.src.SetLabels(a, nil, []string{"UNREAD"})
	e.src.SetLabels(b, []string{"STARRED"}, nil)
	for i := range 10 {
		e.src.Add(fakegmail.Raw(fmt.Sprintf("new%d@example", i), "new"), "INBOX")
	}
	var modifies atomic.Int32
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/modify") {
			modifies.Add(1)
			return http.StatusForbidden, "insufficientPermissions"
		}
		return 0, ""
	})
	sum, err := e.sy.Run(ctx)
	if !errors.Is(err, ErrNeedsSignIn) {
		t.Fatalf("err %v, want ErrNeedsSignIn", err)
	}
	if sum.Copied != 10 || sum.LabelsPending != 2 || sum.Failed != 0 {
		t.Fatalf("run %+v", sum)
	}
	if n := modifies.Load(); n > 4 {
		t.Errorf("%d refused label updates; later ones should be skipped", n)
	}
	run, _ := e.db.LastRun(ctx, state.Gmail)
	if run.Outcome != state.OutcomeInterrupted {
		t.Errorf("outcome %q", run.Outcome)
	}
	// Nothing is lost: after signing in again the changes are applied and
	// nothing is copied twice.
	e.dst.SetFault(nil)
	sum, err = e.sy.Run(ctx)
	if err != nil || sum.Updated != 2 || sum.Copied != 0 {
		t.Fatalf("after sign-in %+v %v", sum, err)
	}
	if n := len(e.dst.Messages()); n != 12 {
		t.Fatalf("dest has %d messages", n)
	}
}

func TestLabelDeletedAtSourceIsRemovedFromCopy(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	work := e.src.AddLabel("Work")
	a := e.src.Add(fakegmail.Raw("a@example", "a"), "INBOX", work)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	aDst := e.copyOf(t, a)
	e.src.DeleteLabel(work)
	e.src.SetLabels(a, []string{"STARRED"}, nil)

	sum, err := e.sy.Run(ctx)
	if err != nil || sum.Updated != 1 {
		t.Fatalf("run %+v %v", sum, err)
	}
	if got, want := e.dstLabelNames(aDst), []string{"INBOX", "STARRED"}; !slices.Equal(got, want) {
		t.Errorf("labels %v, want %v", got, want)
	}
}

func TestIncludingSpamTrashLaterFindsExistingMessages(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(3)
	e.src.Add(fakegmail.Raw("spam@example", "spam"), "SPAM")
	if sum, err := e.sy.Run(ctx); err != nil || sum.Copied != 3 {
		t.Fatalf("first run %+v %v", sum, err)
	}
	e.sy.Opt.IncludeSpamTrash = true
	sum, err := e.sy.Run(ctx)
	if err != nil || sum.Incremental || sum.Copied != 1 {
		t.Fatalf("widened run %+v %v", sum, err)
	}
	// The selection is remembered, so the next run is incremental again.
	sum, err = e.sy.Run(ctx)
	if err != nil || !sum.Incremental || sum.Copied != 0 {
		t.Fatalf("next run %+v %v", sum, err)
	}
}

func TestExpiredHistoryStillMirrorsLabelChanges(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	a := e.src.Add(fakegmail.Raw("a@example", "a"), "INBOX", "UNREAD")
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	aDst := e.copyOf(t, a)
	e.src.SetLabels(a, nil, []string{"UNREAD"})
	e.src.ExpireHistory()

	sum, err := e.sy.Run(ctx)
	if err != nil || !sum.HistoryExpired || sum.Updated != 1 {
		t.Fatalf("run %+v %v", sum, err)
	}
	if got, want := e.dstLabelNames(aDst), []string{"INBOX"}; !slices.Equal(got, want) {
		t.Errorf("labels %v, want %v", got, want)
	}
}

func TestFailedLabelUpdateIsRetriedOnTheCopy(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	a := e.src.Add(fakegmail.Raw("", "no message id"), "INBOX", "UNREAD")
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	aDst := e.copyOf(t, a)
	e.src.SetLabels(a, nil, []string{"UNREAD"})
	var once atomic.Bool
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/modify") && once.CompareAndSwap(false, true) {
			return http.StatusBadRequest, "invalidArgument"
		}
		return 0, ""
	})
	if sum, err := e.sy.Run(ctx); err != nil || sum.Failed != 1 {
		t.Fatalf("failing run %+v %v", sum, err)
	}
	sum, err := e.sy.Run(ctx)
	if err != nil || sum.Updated != 1 || sum.Copied != 0 {
		t.Fatalf("retry run %+v %v", sum, err)
	}
	if n := len(e.dst.Messages()); n != 1 {
		t.Fatalf("dest has %d messages", n)
	}
	if got, want := e.dstLabelNames(aDst), []string{"INBOX"}; !slices.Equal(got, want) {
		t.Errorf("labels %v, want %v", got, want)
	}
	if it, err := e.db.Get(ctx, state.Gmail, a); err != nil || it.Status != state.StatusDone {
		t.Errorf("item %+v %v", it, err)
	}
}

func TestNewDraftWithSparseHistoryIsNotCopied(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(2)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e.src.SparseHistory = true
	e.src.Add(fakegmail.Raw("draft@example", "draft"), "DRAFT")
	e.src.Add(fakegmail.Raw("new@example", "new"), "INBOX")
	sum, err := e.sy.Run(ctx)
	if err != nil || !sum.Incremental || sum.Copied != 1 {
		t.Fatalf("run %+v %v", sum, err)
	}
	if n := len(e.dst.Messages()); n != 3 {
		t.Fatalf("dest has %d messages", n)
	}
}

func TestQuotaWhileReadingHistoryIsAnInterruption(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.seed(2)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e.src.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/history") {
			return http.StatusForbidden, "dailyLimitExceeded"
		}
		return 0, ""
	})
	if _, err := e.sy.Run(ctx); !errors.Is(err, ErrDailyQuota) {
		t.Fatalf("err %v", err)
	}
	run, _ := e.db.LastRun(ctx, state.Gmail)
	if run.Outcome != state.OutcomeInterrupted {
		t.Errorf("outcome %q", run.Outcome)
	}
}

func TestChangesWhileFirstSyncIsPausedAreNotLost(t *testing.T) {
	e := setup(t)
	e.seed(40)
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
	e.settle(t)
	bg := context.Background()
	copied, err := e.db.Copied(bg, state.Gmail)
	if err != nil || len(copied) == 0 {
		t.Fatalf("copied %v %v", copied, err)
	}
	early := copied[0]
	e.src.SetLabels(early.SrcID, []string{"STARRED"}, nil) // while paused

	if _, err := e.sy.Run(bg); err != nil { // finishes the first sync
		t.Fatal(err)
	}
	sum, err := e.sy.Run(bg)
	if err != nil || !sum.Incremental || sum.Updated != 1 {
		t.Fatalf("incremental run %+v %v", sum, err)
	}
	if got := e.dstLabelNames(early.DstID); !slices.Contains(got, "STARRED") {
		t.Errorf("labels %v, want STARRED", got)
	}
}

func TestRenamedLabelIsStillRemovedFromCopy(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	work := e.src.AddLabel("Work")
	a := e.src.Add(fakegmail.Raw("a@example", "a"), "INBOX", work)
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	aDst := e.copyOf(t, a)
	e.src.RenameLabel(work, "Renamed")
	e.src.SetLabels(a, nil, []string{work})

	sum, err := e.sy.Run(ctx)
	if err != nil || sum.Updated != 1 {
		t.Fatalf("run %+v %v", sum, err)
	}
	if got, want := e.dstLabelNames(aDst), []string{"INBOX"}; !slices.Equal(got, want) {
		t.Errorf("labels %v, want %v", got, want)
	}
}

func TestHistoryRecoveryCatchesCopiesMovedToTrashOrDeleted(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	a := e.src.Add(fakegmail.Raw("a@example", "a"), "INBOX", "UNREAD")
	b := e.src.Add(fakegmail.Raw("b@example", "b"), "INBOX")
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	aDst := e.copyOf(t, a)
	e.src.SetLabels(a, []string{"TRASH"}, []string{"UNREAD", "INBOX"})
	e.src.Delete(b)
	e.src.ExpireHistory()

	sum, err := e.sy.Run(ctx)
	if err != nil || !sum.HistoryExpired || sum.Updated != 1 || sum.DeletedAtSource != 2 {
		t.Fatalf("run %+v %v", sum, err)
	}
	if got := e.dstLabelNames(aDst); slices.Contains(got, "UNREAD") {
		t.Errorf("labels %v still unread", got)
	}
	// Each is reported once.
	e.src.ExpireHistory()
	if sum, err := e.sy.Run(ctx); err != nil || sum.DeletedAtSource != 0 {
		t.Fatalf("second recovery %+v %v", sum, err)
	}
}

func TestDeletionAfterFailedLabelUpdateIsReported(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	a := e.src.Add(fakegmail.Raw("a@example", "a"), "INBOX", "UNREAD")
	if _, err := e.sy.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e.src.SetLabels(a, nil, []string{"UNREAD"})
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/modify") {
			return http.StatusBadRequest, "invalidArgument"
		}
		return 0, ""
	})
	if sum, err := e.sy.Run(ctx); err != nil || sum.Failed != 1 {
		t.Fatalf("failing run %+v %v", sum, err)
	}
	e.dst.SetFault(nil)
	e.src.Delete(a)
	sum, err := e.sy.Run(ctx)
	if err != nil || sum.DeletedAtSource != 1 {
		t.Fatalf("run %+v %v", sum, err)
	}
}

func TestStorageFullStopsWithAdvice(t *testing.T) {
	e := setup(t)
	e.seed(3)
	e.dst.SetFault(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/import") {
			return http.StatusForbidden, "storageQuotaExceeded"
		}
		return 0, ""
	})
	sum, err := e.sy.Run(context.Background())
	if !errors.Is(err, ErrStorageFull) || sum.Failed != 0 {
		t.Fatalf("err %v sum %+v", err, sum)
	}
}
