// Package gmailsync copies a whole mailbox from the old account to the new
// one, recording each message in the profile's state so a run can be
// stopped at any point and resumed, and so later runs copy only what is new.
//
// The first run lists every message. Before listing, it notes the source
// mailbox's current historyId; once the listing has been worked through, that
// becomes the cursor. Later runs read the mailbox history from the cursor:
// new messages are copied, label changes are mirrored onto the copies, and
// deletions are reported but never mirrored. If Gmail no longer has history
// that far back (it keeps about a week), the run falls back to a full
// listing, which copies nothing twice.
package gmailsync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"

	"github.com/jeremypoulter/google-sync/internal/gmailcopy"
	"github.com/jeremypoulter/google-sync/internal/retry"
	"github.com/jeremypoulter/google-sync/internal/state"
)

// Options control a sync.
type Options struct {
	// LabelPrefix is put in front of user label names in the new account.
	// Keep it the same between runs.
	LabelPrefix string
	// IncludeSpamTrash also copies Spam and Trash, and mirrors messages
	// moving into them. Off by default: moving a message to Trash in the old
	// account is then treated like deleting it (reported, not mirrored).
	IncludeSpamTrash bool
	// Workers is how many messages are handled at once (default 4).
	Workers int
	// MaxAttempts is how many runs may try a failing message before it is
	// left alone and only reported (default 5).
	MaxAttempts int
}

// DefaultMaxAttempts is how many runs try a failing message by default.
const DefaultMaxAttempts = 5

// Progress is a snapshot reported while a run is going.
type Progress struct {
	Incremental bool
	Listed      int  // source messages (or changes) found so far
	Listing     bool // still listing
	Copied      int
	Updated     int // copies whose labels were updated
	Already     int // already copied, by an earlier run or found in the new account
	Failed      int
	Finished    bool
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

// ErrStorageFull is returned when the new account ran out of storage. The
// run stopped cleanly; free up space or add storage, then run it again.
var ErrStorageFull = errors.New("the new account is out of storage space; free some up or add Google One storage, then run the sync again")

// Summary is what a run did.
type Summary struct {
	RunID int64
	// Incremental is true when the run read the mailbox history rather than
	// listing every message.
	Incremental bool
	// HistoryExpired is true when an incremental run found the history gone
	// and fell back to a full listing.
	HistoryExpired bool
	Listed         int
	Copied         int
	Updated        int
	Already        int
	Failed         int
	// DeletedAtSource counts copied messages deleted (or moved to Trash or
	// Spam) in the old account since; they are kept in the new account.
	DeletedAtSource int
	// LabelsPending counts label changes not applied because the new
	// account's sign-in lacks permission; the run then returns
	// ErrNeedsSignIn and the next run after signing in applies them.
	LabelsPending int
	// GaveUp is how many messages have failed MaxAttempts times and are no
	// longer retried (they are in the report).
	GaveUp int
}

type job struct {
	id string
	// refresh means the message's labels may have changed: re-read them
	// and mirror the difference if it is already copied.
	refresh bool
}

// ErrNeedsSignIn is returned when the new account's sign-in does not allow
// changing labels on existing messages (accounts signed in with the M0
// build). Signing in to the new account again fixes it.
var ErrNeedsSignIn = errors.New("the new account's sign-in does not allow updating labels on copied mail; run \"gmigrate signin new\" again, then sync again")

var errHistoryExpired = errors.New("history expired")

// Run does one sync: a full listing the first time, then incremental.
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
	cp := &gmailcopy.Copier{Src: s.Src, Dst: s.Dst, Opt: gmailcopy.Options{LabelPrefix: s.Opt.LabelPrefix},
		Labels: labelStore{s.DB}}
	w := &worker{s: s, cp: cp, runID: runID, maxAttempts: maxAttempts}
	defer func() {
		sum.Listed, sum.Copied = int(w.listed.Load()), int(w.copied.Load())
		sum.Updated, sum.Already = int(w.updated.Load()), int(w.already.Load())
		sum.Failed, sum.DeletedAtSource = int(w.failed.Load()), int(w.deleted.Load())
		sum.LabelsPending = int(w.pending.Load())
		// Record the outcome even if ctx was cancelled.
		_ = s.DB.EndRun(context.WithoutCancel(ctx), runID, outcome)
	}()

	// Decide what this run feeds to the workers.
	var feed func(context.Context, chan<- job) error
	var newCursor string
	refreshAll := false // a recovery listing also re-checks labels of copies
	cursor, err := s.DB.Cursor(ctx, state.Gmail)
	historyID, coversSpamTrash := strings.CutSuffix(cursor, spamTrashSuffix)
	switch {
	case err == nil && s.Opt.IncludeSpamTrash && !coversSpamTrash:
		// The history only tracked messages outside Spam and Trash, so
		// list everything once to find the newly included ones.
		refreshAll = true
		if err := s.DB.AddEvent(ctx, runID, state.Event{Kind: state.EventWarning,
			Detail: "now including Spam and Trash; checked every message"}); err != nil {
			return sum, err
		}
	case err == nil:
		ch, next, herr := s.readHistory(ctx, historyID, w)
		switch {
		case errors.Is(herr, errHistoryExpired):
			sum.HistoryExpired, refreshAll = true, true
			if err := s.DB.AddEvent(ctx, runID, state.Event{Kind: state.EventWarning,
				Detail: "Gmail no longer has the change history since the last run; checked every message instead"}); err != nil {
				return sum, err
			}
		case herr != nil:
			if errors.Is(herr, ErrDailyQuota) || errors.Is(herr, ErrStorageFull) || ctx.Err() != nil {
				outcome = state.OutcomeInterrupted
			}
			return sum, herr
		default:
			sum.Incremental, w.incremental = true, true
			newCursor = next
			feed = func(ctx context.Context, out chan<- job) error { return s.feedChanges(ctx, ch, out, w) }
		}
	case !errors.Is(err, state.ErrNotFound):
		return sum, err
	}
	if feed == nil {
		// The history point the listing starts from is kept until the
		// listing completes, so changes made while an interrupted listing
		// waits to be resumed are still read from history afterwards.
		start, err := s.DB.Cursor(ctx, listStartKey)
		switch {
		case errors.Is(err, state.ErrNotFound):
			prof, err := s.Src.Users.GetProfile("me").Context(ctx).Do()
			if err != nil {
				return sum, fmt.Errorf("reading old mailbox: %w", err)
			}
			start = strconv.FormatUint(prof.HistoryId, 10)
			if err := s.DB.SetCursor(ctx, listStartKey, start); err != nil {
				return sum, err
			}
		case err != nil:
			return sum, err
		}
		newCursor = start
		w.recovering = refreshAll
		feed = func(ctx context.Context, out chan<- job) error { return s.list(ctx, out, w, refreshAll) }
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	jobs := make(chan job, 1000)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for j := range jobs {
				if err := w.one(ctx, j); err != nil {
					cancel(err)
				}
			}
		})
	}
	feedErr := feed(ctx, jobs)
	close(jobs)
	wg.Wait()

	switch cause := context.Cause(ctx); {
	case errors.Is(cause, ErrDailyQuota), errors.Is(cause, ErrStorageFull), errors.Is(cause, ErrNeedsSignIn):
		outcome = state.OutcomeInterrupted
		return sum, cause
	case cause != nil && !errors.Is(cause, context.Canceled):
		return sum, cause
	case ctx.Err() != nil:
		outcome = state.OutcomeInterrupted
		return sum, ctx.Err()
	case feedErr != nil:
		return sum, feedErr
	}

	failed, err := s.DB.Failed(ctx, state.Gmail, 0)
	if err != nil {
		return sum, err
	}
	for _, it := range failed {
		if it.Attempts >= maxAttempts {
			sum.GaveUp++
		}
	}
	if w.needsSignIn.Load() {
		// Mail is copied, but some label changes are not. Keep the old
		// cursor so the next run, after signing in again, sees them.
		outcome = state.OutcomeInterrupted
		s.report(w, false, true)
		return sum, ErrNeedsSignIn
	}
	if s.Opt.IncludeSpamTrash {
		newCursor += spamTrashSuffix
	}
	if err := s.DB.SetCursor(ctx, state.Gmail, newCursor); err != nil {
		return sum, err
	}
	if err := s.DB.ClearCursor(ctx, listStartKey); err != nil {
		return sum, err
	}
	outcome = state.OutcomeCompleted
	s.report(w, false, true)
	return sum, nil
}

// spamTrashSuffix marks a saved history cursor whose earlier runs included
// Spam and Trash.
const spamTrashSuffix = "+spamtrash"

// listStartKey holds the history point a full listing started from until
// that listing completes.
const listStartKey = state.Gmail + "-list-start"

// list pages through every source message and feeds them all; the workers
// skip those already recorded, or with refresh, re-check their labels.
func (s *Syncer) list(ctx context.Context, out chan<- job, w *worker, refresh bool) error {
	q := "-in:chats -in:drafts"
	page := ""
	var seen map[string]bool
	if refresh {
		seen = map[string]bool{}
	}
	for {
		call := s.Src.Users.Messages.List("me").Q(q).MaxResults(500).
			IncludeSpamTrash(s.Opt.IncludeSpamTrash).Fields("messages(id),nextPageToken").Context(ctx)
		if page != "" {
			call = call.PageToken(page)
		}
		resp, err := call.Do()
		if err != nil {
			if stop := stopErr(err); stop != nil {
				return stop
			}
			return fmt.Errorf("listing old mailbox: %w", err)
		}
		for _, m := range resp.Messages {
			w.listed.Add(1)
			if seen != nil {
				seen[m.Id] = true
			}
			select {
			case out <- job{id: m.Id, refresh: refresh}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		s.report(w, resp.NextPageToken != "", false)
		if resp.NextPageToken == "" {
			break
		}
		page = resp.NextPageToken
	}
	if !refresh {
		return nil
	}
	// Copies the listing left out (moved to Spam or Trash, or deleted)
	// still need their changes picked up.
	copied, err := s.DB.Copied(ctx, state.Gmail)
	if err != nil {
		return err
	}
	for _, it := range copied {
		if seen[it.SrcID] {
			continue
		}
		select {
		case out <- job{id: it.SrcID, refresh: true}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// changes is what the mailbox history says happened since the cursor.
type changes struct {
	order   []string        // message IDs in the order first seen
	refresh map[string]bool // id -> labels may have changed
	deleted []string
}

// readHistory reads every history page since the cursor. It returns the
// history ID to save once the changes are applied.
func (s *Syncer) readHistory(ctx context.Context, cursor string, w *worker) (*changes, string, error) {
	start, err := strconv.ParseUint(cursor, 10, 64)
	if err != nil {
		return nil, "", errHistoryExpired // unreadable cursor: start over
	}
	ch := &changes{refresh: map[string]bool{}}
	see := func(id string, refresh bool) {
		r, ok := ch.refresh[id]
		if !ok {
			ch.order = append(ch.order, id)
		}
		ch.refresh[id] = r || refresh
	}
	page, next := "", cursor
	for {
		call := s.Src.Users.History.List("me").StartHistoryId(start).MaxResults(500).
			HistoryTypes("messageAdded", "messageDeleted", "labelAdded", "labelRemoved").Context(ctx)
		if page != "" {
			call = call.PageToken(page)
		}
		resp, err := call.Do()
		if err != nil {
			var gerr *googleapi.Error
			if errors.As(err, &gerr) && gerr.Code == http.StatusNotFound {
				return nil, "", errHistoryExpired
			}
			if stop := stopErr(err); stop != nil {
				return nil, "", stop
			}
			return nil, "", fmt.Errorf("reading old mailbox changes: %w", err)
		}
		for _, h := range resp.History {
			for _, a := range h.MessagesAdded {
				if a.Message != nil && !s.excluded(a.Message.LabelIds) {
					see(a.Message.Id, false)
				}
			}
			for _, a := range h.LabelsAdded {
				if a.Message != nil {
					see(a.Message.Id, true)
				}
			}
			for _, a := range h.LabelsRemoved {
				if a.Message != nil {
					see(a.Message.Id, true)
				}
			}
			for _, d := range h.MessagesDeleted {
				if d.Message != nil {
					ch.deleted = append(ch.deleted, d.Message.Id)
				}
			}
		}
		if resp.HistoryId != 0 {
			next = strconv.FormatUint(resp.HistoryId, 10)
		}
		w.listed.Store(int64(len(ch.order)))
		s.report(w, resp.NextPageToken != "", false)
		if resp.NextPageToken == "" {
			return ch, next, nil
		}
		page = resp.NextPageToken
	}
}

// feedChanges sends history changes and earlier failures to the workers and
// reports source deletions of copied messages.
func (s *Syncer) feedChanges(ctx context.Context, ch *changes, out chan<- job, w *worker) error {
	gone := map[string]bool{}
	for _, id := range ch.deleted {
		gone[id] = true
		it, err := s.DB.Get(ctx, state.Gmail, id)
		if errors.Is(err, state.ErrNotFound) || (err == nil && (it.DstID == "" || it.Status == state.StatusSkipped)) {
			continue // never copied, or already reported
		}
		if err != nil {
			return err
		}
		if err := w.goneAtSource(ctx, it); err != nil {
			return err
		}
	}
	send := func(j job) error {
		select {
		case out <- j:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, id := range ch.order {
		if gone[id] {
			continue
		}
		if err := send(job{id: id, refresh: ch.refresh[id]}); err != nil {
			return err
		}
	}
	// No full listing on incremental runs, so retry earlier failures here.
	failed, err := s.DB.Failed(ctx, state.Gmail, w.maxAttempts)
	if err != nil {
		return err
	}
	for _, it := range failed {
		if _, seen := ch.refresh[it.SrcID]; seen || gone[it.SrcID] {
			continue
		}
		if err := send(job{id: it.SrcID}); err != nil {
			return err
		}
	}
	return nil
}

// excluded reports whether a message with these labels is not copied.
func (s *Syncer) excluded(labels []string) bool {
	for _, l := range labels {
		switch l {
		case "DRAFT", "CHAT":
			return true
		case "SPAM", "TRASH":
			if !s.Opt.IncludeSpamTrash {
				return true
			}
		}
	}
	return false
}

// mirrored drops labels whose changes are not mirrored.
func (s *Syncer) mirrored(labels []string) []string {
	if s.Opt.IncludeSpamTrash {
		return labels
	}
	return slices.DeleteFunc(slices.Clone(labels), func(l string) bool { return l == "SPAM" || l == "TRASH" })
}

type worker struct {
	s           *Syncer
	cp          *gmailcopy.Copier
	runID       int64
	maxAttempts int
	incremental bool

	listed, copied, updated, already, failed, deleted, pending atomic.Int64
	// needsSignIn is set once the new account refuses a label change for
	// lack of permission; later label changes are then skipped, but new
	// mail is still copied.
	needsSignIn atomic.Bool
	// recovering is set when a full listing stands in for lost history.
	recovering bool
}

// one handles a single message. It returns an error only for problems that
// should stop the whole run.
func (w *worker) one(ctx context.Context, j job) error {
	if ctx.Err() != nil {
		return nil
	}
	db := w.s.DB
	it, err := db.Get(ctx, state.Gmail, j.id)
	switch {
	case errors.Is(err, state.ErrNotFound):
	case err != nil:
		return err
	case it.Status == state.StatusDone || it.Status == state.StatusSkipped:
		if j.refresh && it.Status == state.StatusDone {
			return w.refreshLabels(ctx, it)
		}
		w.already.Add(1)
		w.s.report(w, !w.incremental, false)
		return nil
	case it.Status == state.StatusFailed && it.Attempts >= w.maxAttempts:
		// Given up on (counted in Summary.GaveUp); list it in this run too.
		return db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventFailed, SrcID: j.id,
			Detail: "no longer retried after " + strconv.Itoa(it.Attempts) + " attempts: " + it.LastError})
	case it.Status == state.StatusFailed && it.DstID != "":
		// Copied earlier; a label update failed. Retry the update on the
		// existing copy rather than copying again.
		return w.refreshLabels(ctx, it)
	}

	if w.incremental {
		// History entries may not carry labels, and a failed message may
		// have moved since: check it is something we copy.
		labels, gone, err := w.sourceLabels(ctx, j.id)
		if err != nil {
			return w.fail(ctx, j.id, err)
		}
		if gone || w.s.excluded(labels) {
			return nil
		}
	}

	res, err := w.cp.Copy(ctx, j.id)
	if err != nil {
		var gerr *googleapi.Error
		if w.incremental && errors.As(err, &gerr) && gerr.Code == http.StatusNotFound {
			return nil // deleted at source before we got to it
		}
		return w.fail(ctx, j.id, err)
	}
	// The copy exists now, so record it even if the run is being stopped:
	// a message without a Message-ID would otherwise be imported again.
	rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stop()
	if err := db.Put(rctx, state.Item{
		Service: state.Gmail, SrcID: j.id, DstID: res.DestID,
		SrcVersion: LabelVersion(res.SourceLabels), Status: state.StatusDone,
	}); err != nil {
		return err
	}
	ev := state.Event{Kind: state.EventCopied, SrcID: j.id, Name: res.MessageID}
	if res.Skipped {
		ev.Kind, ev.Detail = state.EventSkipped, "already in the new account"
		w.already.Add(1)
	} else {
		w.copied.Add(1)
	}
	if err := db.AddEvent(rctx, w.runID, ev); err != nil {
		return err
	}
	w.s.report(w, !w.incremental, false)
	return nil
}

// fail records a failed attempt, unless the run is stopping or out of quota.
func (w *worker) fail(ctx context.Context, id string, err error) error {
	if ctx.Err() != nil {
		return nil // stopping; the next run retries this one
	}
	if stop := stopErr(err); stop != nil {
		return stop
	}
	if _, ferr := w.s.DB.Fail(ctx, state.Gmail, id, err); ferr != nil {
		return ferr
	}
	w.failed.Add(1)
	return w.s.DB.AddEvent(ctx, w.runID, state.Event{Kind: state.EventFailed, SrcID: id, Detail: err.Error()})
}

func (w *worker) sourceLabels(ctx context.Context, id string) (labels []string, gone bool, err error) {
	m, err := w.s.Src.Users.Messages.Get("me", id).Format("minimal").Fields("labelIds").Context(ctx).Do()
	if err != nil {
		var gerr *googleapi.Error
		if errors.As(err, &gerr) && gerr.Code == http.StatusNotFound {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("reading labels of %s: %w", id, err)
	}
	return m.LabelIds, false, nil
}

// refreshLabels mirrors the difference between the labels recorded when a
// message was last synced and its labels now. Labels added or removed in
// the new account by the person are left alone.
func (w *worker) refreshLabels(ctx context.Context, it *state.Item) error {
	now, gone, err := w.sourceLabels(ctx, it.SrcID)
	if err != nil {
		return w.fail(ctx, it.SrcID, err)
	}
	if gone {
		if w.recovering {
			return w.goneAtSource(ctx, it) // no history to report it from
		}
		return nil // reported from the history's deletion record
	}
	before := splitLabels(it.SrcVersion)
	if LabelVersion(now) == LabelVersion(before) {
		w.already.Add(1)
		if it.Status != state.StatusDone {
			it.Status = state.StatusDone
			return w.s.DB.Put(ctx, *it)
		}
		return nil
	}
	cur, old := w.s.mirrored(now), w.s.mirrored(before)
	add := slices.DeleteFunc(slices.Clone(cur), func(l string) bool { return slices.Contains(old, l) })
	remove := slices.DeleteFunc(slices.Clone(old), func(l string) bool { return slices.Contains(cur, l) })
	if len(add) > 0 || len(remove) > 0 {
		if w.needsSignIn.Load() {
			w.pending.Add(1) // left for the run after signing in again
			return nil
		}
		if err := w.cp.ModifyLabels(ctx, it.DstID, add, remove); err != nil {
			if insufficientScope(err) {
				w.needsSignIn.Store(true)
				w.pending.Add(1)
				return nil
			}
			return w.fail(ctx, it.SrcID, err)
		}
	}
	if !w.s.Opt.IncludeSpamTrash {
		for _, l := range []string{"TRASH", "SPAM"} {
			if slices.Contains(now, l) && !slices.Contains(before, l) {
				if err := w.deletedAtSource(ctx, it.SrcID, "moved to "+strings.ToLower(l)+" in the old account; kept in the new one"); err != nil {
					return err
				}
			}
		}
	}
	it.SrcVersion, it.Status = LabelVersion(now), state.StatusDone
	if err := w.s.DB.Put(ctx, *it); err != nil {
		return err
	}
	if len(add) > 0 || len(remove) > 0 {
		w.updated.Add(1)
		detail := fmt.Sprintf("labels added %v, removed %v", add, remove)
		if err := w.s.DB.AddEvent(ctx, w.runID, state.Event{Kind: state.EventUpdated, SrcID: it.SrcID, Detail: detail}); err != nil {
			return err
		}
	}
	w.s.report(w, false, false)
	return nil
}

func insufficientScope(err error) bool {
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) || gerr.Code != http.StatusForbidden {
		return false
	}
	for _, e := range gerr.Errors {
		if e.Reason == "insufficientPermissions" {
			return true
		}
	}
	return strings.Contains(gerr.Message, "ACCESS_TOKEN_SCOPE_INSUFFICIENT") ||
		strings.Contains(gerr.Body, "ACCESS_TOKEN_SCOPE_INSUFFICIENT")
}

// goneAtSource reports a copied message deleted in the old account and stops
// tracking it, so it is reported once.
func (w *worker) goneAtSource(ctx context.Context, it *state.Item) error {
	if err := w.deletedAtSource(ctx, it.SrcID, "deleted in the old account; kept in the new one"); err != nil {
		return err
	}
	it.Status, it.LastError = state.StatusSkipped, "deleted in the old account"
	return w.s.DB.Put(ctx, *it)
}

func (w *worker) deletedAtSource(ctx context.Context, id, detail string) error {
	w.deleted.Add(1)
	return w.s.DB.AddEvent(ctx, w.runID, state.Event{Kind: state.EventDeleted, SrcID: id, Detail: detail})
}

func (s *Syncer) report(w *worker, listing, finished bool) {
	if s.Progress == nil {
		return
	}
	s.Progress(Progress{
		Incremental: w.incremental,
		Listed:      int(w.listed.Load()), Listing: listing, Copied: int(w.copied.Load()),
		Updated: int(w.updated.Load()), Already: int(w.already.Load()), Failed: int(w.failed.Load()),
		Finished: finished,
	})
}

// LabelVersion is the source label set as stored in state, so the next run
// can tell when labels change.
func LabelVersion(ids []string) string {
	s := slices.Clone(ids)
	slices.Sort(s)
	return strings.Join(s, ",")
}

func splitLabels(v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// labelStore keeps the Gmail label mapping in the state database.
type labelStore struct{ db *state.DB }

func (l labelStore) LabelDest(ctx context.Context, srcLabelID string) (string, bool, error) {
	it, err := l.db.Get(ctx, state.GmailLabel, srcLabelID)
	if errors.Is(err, state.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return it.DstID, true, nil
}

func (l labelStore) SetLabelDest(ctx context.Context, srcLabelID, dstLabelID string) error {
	return l.db.Put(ctx, state.Item{Service: state.GmailLabel, SrcID: srcLabelID, DstID: dstLabelID, Status: state.StatusDone})
}

// stopErr turns errors that should stop the whole run into this package's
// clear versions, or returns nil.
func stopErr(err error) error {
	switch {
	case errors.Is(err, ErrStorageFull):
		return ErrStorageFull
	case errors.Is(err, ErrDailyQuota):
		return ErrDailyQuota
	case retry.IsStorageFull(err):
		return ErrStorageFull
	case retry.IsDailyQuota(err):
		return ErrDailyQuota
	}
	return nil
}
