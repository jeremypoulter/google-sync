// Package gmailsync copies a whole mailbox from the old account to the new
// one, recording each message in the profile's state so a run can be
// stopped at any point and resumed, and so later runs copy only what is new.
//
// The first run lists every message. Before listing, it notes the source
// mailbox's current historyId; once the listing has been worked through, that
// becomes the cursor, so anything that arrived during the run is picked up
// by the next one.
package gmailsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/api/gmail/v1"

	"github.com/jeremypoulter/google-sync/internal/gmailcopy"
	"github.com/jeremypoulter/google-sync/internal/retry"
	"github.com/jeremypoulter/google-sync/internal/state"
)

// Options control a sync.
type Options struct {
	// LabelPrefix is put in front of user label names in the new account.
	// Keep it the same between runs.
	LabelPrefix string
	// IncludeSpamTrash also copies Spam and Trash. Off by default.
	IncludeSpamTrash bool
	// Workers is how many messages are copied at once (default 4).
	Workers int
	// MaxAttempts is how many runs may try a failing message before it is
	// left alone and only reported (default 5).
	MaxAttempts int
}

// DefaultMaxAttempts is how many runs try a failing message by default.
const DefaultMaxAttempts = 5

// Progress is a snapshot reported while a run is going.
type Progress struct {
	Listed   int  // source messages found so far
	Listing  bool // still listing
	Copied   int
	Already  int // already copied, by an earlier run or found in the new account
	Failed   int
	Finished bool
}

// Syncer copies a mailbox.
type Syncer struct {
	Src, Dst *gmail.Service
	DB       *state.DB
	Opt      Options
	// Progress, if set, is called from several goroutines; it must be quick.
	Progress func(Progress)
}

// ErrDailyQuota is returned when Google's daily limit was reached; the run
// stopped cleanly and can be repeated later.
var ErrDailyQuota = errors.New("the daily Gmail limit for this account was reached; run the sync again tomorrow to carry on")

// Summary is what a run did.
type Summary struct {
	RunID   int64
	Listed  int
	Copied  int
	Already int
	Failed  int
	// GaveUp is how many messages have failed MaxAttempts times and are no
	// longer retried (they are in the report).
	GaveUp int
}

// Run does one sync: a full listing the first time.
func (s *Syncer) Run(ctx context.Context) (*Summary, error) {
	workers := s.Opt.Workers
	if workers <= 0 {
		workers = 4
	}
	maxAttempts := s.Opt.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	runID, err := s.DB.StartRun(ctx, state.Gmail)
	if err != nil {
		return nil, err
	}
	sum := &Summary{RunID: runID}
	outcome := state.OutcomeFailed
	var w *worker
	defer func() {
		if w != nil {
			sum.Listed, sum.Copied = int(w.listed.Load()), int(w.copied.Load())
			sum.Already, sum.Failed = int(w.already.Load()), int(w.failed.Load())
		}
		// Record the outcome even if ctx was cancelled.
		_ = s.DB.EndRun(context.WithoutCancel(ctx), runID, outcome)
	}()

	prof, err := s.Src.Users.GetProfile("me").Context(ctx).Do()
	if err != nil {
		return sum, fmt.Errorf("reading old mailbox: %w", err)
	}
	startHistory := strconv.FormatUint(prof.HistoryId, 10)

	cp := &gmailcopy.Copier{Src: s.Src, Dst: s.Dst, Opt: gmailcopy.Options{LabelPrefix: s.Opt.LabelPrefix}}
	w = &worker{s: s, cp: cp, runID: runID, maxAttempts: maxAttempts}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	ids := make(chan string, 1000)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for id := range ids {
				if err := w.one(ctx, id); err != nil {
					cancel(err)
				}
			}
		})
	}

	listErr := s.list(ctx, ids, w)
	close(ids)
	wg.Wait()

	switch cause := context.Cause(ctx); {
	case errors.Is(cause, ErrDailyQuota):
		outcome = state.OutcomeInterrupted
		return sum, ErrDailyQuota
	case cause != nil && !errors.Is(cause, context.Canceled):
		return sum, cause
	case ctx.Err() != nil:
		outcome = state.OutcomeInterrupted
		return sum, ctx.Err()
	case listErr != nil:
		return sum, listErr
	}

	// Earlier failures not seen in this listing (e.g. moved to Trash since)
	// are left as they are; failures seen here were retried above.
	gaveUp, err := s.DB.Failed(ctx, state.Gmail, 0)
	if err != nil {
		return sum, err
	}
	for _, it := range gaveUp {
		if it.Attempts >= maxAttempts {
			sum.GaveUp++
		}
	}
	if err := s.DB.SetCursor(ctx, state.Gmail, startHistory); err != nil {
		return sum, err
	}
	outcome = state.OutcomeCompleted
	s.report(w, false, true)
	return sum, nil
}

// list pages through every source message and feeds those not yet copied.
func (s *Syncer) list(ctx context.Context, ids chan<- string, w *worker) error {
	q := "-in:chats -in:drafts"
	page := ""
	for {
		call := s.Src.Users.Messages.List("me").Q(q).MaxResults(500).
			IncludeSpamTrash(s.Opt.IncludeSpamTrash).Fields("messages(id),nextPageToken").Context(ctx)
		if page != "" {
			call = call.PageToken(page)
		}
		resp, err := call.Do()
		if err != nil {
			if retry.IsDailyQuota(err) {
				return ErrDailyQuota
			}
			return fmt.Errorf("listing old mailbox: %w", err)
		}
		for _, m := range resp.Messages {
			w.listed.Add(1)
			select {
			case ids <- m.Id:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		s.report(w, resp.NextPageToken != "", false)
		if resp.NextPageToken == "" {
			return nil
		}
		page = resp.NextPageToken
	}
}

type worker struct {
	s           *Syncer
	cp          *gmailcopy.Copier
	runID       int64
	maxAttempts int

	listed, copied, already, failed atomic.Int64
}

// one copies a single message unless it is already recorded. It returns an
// error only for problems that should stop the whole run.
func (w *worker) one(ctx context.Context, id string) error {
	if ctx.Err() != nil {
		return nil
	}
	db := w.s.DB
	it, err := db.Get(ctx, state.Gmail, id)
	switch {
	case errors.Is(err, state.ErrNotFound):
	case err != nil:
		return err
	case it.Status == state.StatusDone || it.Status == state.StatusSkipped:
		w.already.Add(1)
		w.s.report(w, true, false)
		return nil
	case it.Status == state.StatusFailed && it.Attempts >= w.maxAttempts:
		// Given up on (counted in Summary.GaveUp); list it in this run too.
		return db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventFailed, SrcID: id,
			Detail: "no longer retried after " + strconv.Itoa(it.Attempts) + " attempts: " + it.LastError})
	}

	res, err := w.cp.Copy(ctx, id)
	if err != nil {
		if ctx.Err() != nil {
			return nil // stopping; the next run retries this one
		}
		if retry.IsDailyQuota(err) {
			return ErrDailyQuota
		}
		if _, ferr := db.Fail(ctx, state.Gmail, id, err); ferr != nil {
			return ferr
		}
		w.failed.Add(1)
		return db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventFailed, SrcID: id, Detail: err.Error()})
	}
	// The copy exists now, so record it even if the run is being stopped:
	// a message without a Message-ID would otherwise be imported again.
	rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stop()
	if err := db.Put(rctx, state.Item{
		Service: state.Gmail, SrcID: id, DstID: res.DestID,
		SrcVersion: LabelVersion(res.SourceLabels), Status: state.StatusDone,
	}); err != nil {
		return err
	}
	ev := state.Event{Kind: state.EventCopied, SrcID: id, Name: res.MessageID}
	if res.Skipped {
		ev.Kind, ev.Detail = state.EventSkipped, "already in the new account"
		w.already.Add(1)
	} else {
		w.copied.Add(1)
	}
	if err := db.AddEvent(rctx, w.runID, ev); err != nil {
		return err
	}
	w.s.report(w, true, false)
	return nil
}

func (s *Syncer) report(w *worker, listing, finished bool) {
	if s.Progress == nil {
		return
	}
	s.Progress(Progress{
		Listed: int(w.listed.Load()), Listing: listing, Copied: int(w.copied.Load()),
		Already: int(w.already.Load()), Failed: int(w.failed.Load()), Finished: finished,
	})
}

// LabelVersion is the source label set as stored in state, so the next run
// can tell when labels change.
func LabelVersion(ids []string) string {
	s := slices.Clone(ids)
	slices.Sort(s)
	return strings.Join(s, ",")
}
