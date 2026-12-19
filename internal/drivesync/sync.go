// Package drivesync copies a person's whole My Drive (the files they own)
// from the old account to the new one, recreating the folder tree, and
// records each item in the profile's state so a run can be stopped and
// resumed.
//
// Each file is copied with drivecopy (temporary share, server-side copy,
// share removed). Folders are created in the new account and tagged with
// appProperties.srcId like files, so the mapping can be rebuilt if the state
// file is lost.
//
// Before listing, the run asks the source for a change token; once the
// listing has been worked through it becomes the cursor for incremental
// runs.
package drivesync

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/api/drive/v3"

	"github.com/jeremypoulter/google-sync/internal/drivecopy"
	"github.com/jeremypoulter/google-sync/internal/retry"
	"github.com/jeremypoulter/google-sync/internal/state"
)

// FolderMime is Drive's folder type.
const FolderMime = "application/vnd.google-apps.folder"

// notCopyable are Google types that files.copy cannot copy and that have
// no downloadable content. They are reported, not copied.
var notCopyable = map[string]string{
	"application/vnd.google-apps.shortcut":    "shortcuts are not copied; the file they point to is copied if you own it",
	"application/vnd.google-apps.site":        "Google Sites cannot be copied by the Drive API; see the cutover checklist",
	"application/vnd.google-apps.map":         "My Maps cannot be copied by the Drive API; export it as KML from My Maps",
	"application/vnd.google-apps.fusiontable": "Fusion Tables no longer exist",
	"application/vnd.google-apps.jam":         "Jamboards cannot be copied by the Drive API; export them as PDF",
}

// Options control a sync.
type Options struct {
	// DstFolder is the folder in the new account that stands for the old
	// My Drive; "" means the new account's My Drive.
	DstFolder string
	// Workers is how many files are copied at once (default 4).
	Workers int
	// MaxAttempts is how many runs may try a failing file before it is left
	// alone and only reported (default 5).
	MaxAttempts int
}

// Progress is a snapshot reported while a run is going.
type Progress struct {
	Listed   int
	Listing  bool
	Folders  int // folders created
	Copied   int
	Updated  int
	Already  int
	Skipped  int
	Failed   int
	Finished bool
}

// Summary is what a run did.
type Summary struct {
	RunID int64
	// Incremental is true when the run read the change log rather than
	// listing everything.
	Incremental bool
	Listed      int
	Folders     int
	Copied      int
	Updated     int // re-copied because the source changed, or renamed or moved
	Already     int
	Skipped     int // not copyable, reported
	Conflicts   int // edited on both sides, left alone
	Failed      int
	GaveUp      int
	// DeletedAtSource counts copied files deleted or trashed in the old
	// account since; they are kept in the new account.
	DeletedAtSource int
	// DeletedAtDest counts copies deleted or trashed in the new account
	// whose source changed; they are left deleted.
	DeletedAtDest int
	// SharesLeft counts temporary shares that could not be removed; they
	// are in the state's share record and removed at the next start.
	SharesLeft int
}

// Syncer copies a My Drive.
type Syncer struct {
	Src, Dst *drive.Service
	DB       *state.DB
	// DstEmail is the new account's address, for the temporary shares.
	DstEmail string
	// SrcEmail is the old account's address; each temporary share is
	// recorded in the state under it until the share is removed.
	SrcEmail string
	Opt      Options
	// Progress, if set, is called from several goroutines; it must be quick.
	Progress func(Progress)
}

// shareRecord keeps temporary shares in the state database.
type shareRecord struct {
	db       *state.DB
	srcEmail string
}

func (r shareRecord) IntendShare(ctx context.Context, fileID string) error {
	return r.db.IntendShare(ctx, fileID, r.srcEmail)
}

func (r shareRecord) ShareGranted(ctx context.Context, fileID, permID string) error {
	return r.db.ShareGranted(ctx, fileID, permID)
}

func (r shareRecord) ShareRemoved(ctx context.Context, fileID string) error {
	return r.db.ShareRemoved(ctx, fileID)
}

// ErrDailyQuota is returned when a daily Drive limit was reached.
var ErrDailyQuota = errors.New("a daily Google Drive limit for this account was reached; run the sync again tomorrow to carry on")

// DefaultMaxAttempts is how many runs try a failing file by default.
const DefaultMaxAttempts = 5

// ErrStorageFull is returned when the new account ran out of storage. The
// run stopped cleanly; free up space or add storage, then run it again.
var ErrStorageFull = errors.New("the new account is out of storage space; free some up or add Google One storage, then run the sync again")

// listFields are the file fields every listing needs.
const listFields = "id,name,mimeType,parents,modifiedTime,md5Checksum,size,trashed"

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
	runID, err := s.DB.StartRun(ctx, state.Drive)
	if err != nil {
		return nil, err
	}
	sum := &Summary{RunID: runID}
	outcome := state.OutcomeFailed
	w := &worker{s: s, runID: runID, maxAttempts: maxAttempts, workers: workers,
		cp: &drivecopy.Copier{Src: s.Src, Dst: s.Dst, DstEmail: s.DstEmail, Shares: shareRecord{s.DB, s.SrcEmail}}}
	defer func() {
		w.fill(sum)
		_ = s.DB.EndRun(context.WithoutCancel(ctx), runID, outcome)
	}()

	var next string
	cursor, err := s.DB.Cursor(ctx, state.Drive)
	switch {
	case err == nil:
		sum.Incremental, w.incremental = true, true
		next, err = s.incremental(ctx, w, cursor)
	case errors.Is(err, state.ErrNotFound):
		next, err = s.full(ctx, w)
	}
	switch {
	case errors.Is(err, ErrDailyQuota), errors.Is(err, ErrStorageFull), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		outcome = state.OutcomeInterrupted
		return sum, err
	case err != nil:
		return sum, err
	}

	interrupted := func(err error) error {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			outcome = state.OutcomeInterrupted
		}
		return err
	}
	failed, err := s.DB.Failed(ctx, state.Drive, 0)
	if err != nil {
		return sum, interrupted(err)
	}
	for _, it := range failed {
		if it.Attempts >= maxAttempts {
			sum.GaveUp++
		}
	}
	if err := s.DB.SetCursor(ctx, state.Drive, next); err != nil {
		return sum, interrupted(err)
	}
	outcome = state.OutcomeCompleted
	w.report(false, true)
	return sum, nil
}

// full lists everything the old account owns and copies what is missing.
// It returns the change token to continue from.
func (s *Syncer) full(ctx context.Context, w *worker) (string, error) {
	start, err := s.Src.Changes.GetStartPageToken().Context(ctx).Do()
	if err != nil {
		return "", w.quotaOr(fmt.Errorf("reading old Drive: %w", err))
	}
	root, err := s.Src.Files.Get("root").Fields("id").Context(ctx).Do()
	if err != nil {
		return "", w.quotaOr(fmt.Errorf("reading old Drive: %w", err))
	}
	files, err := s.listOwned(ctx, w)
	if err != nil {
		return "", err
	}

	// Folders first, parents before children, so every file has its folder.
	tree := newTree(root.Id, files)
	for _, f := range tree.foldersTopDown() {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := w.folder(ctx, f, tree); err != nil {
			return "", err
		}
	}
	var todo []*drive.File
	for _, f := range files {
		if f.MimeType != FolderMime {
			todo = append(todo, f)
		}
	}
	err = w.parallel(ctx, todo, func(ctx context.Context, f *drive.File) error {
		return w.file(ctx, f, tree)
	})
	return start.StartPageToken, err
}

// parallel runs fn over files with the worker count. It returns the first
// error that stopped the run, or the context's error.
func (w *worker) parallel(ctx context.Context, files []*drive.File, fn func(context.Context, *drive.File) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	jobs := make(chan *drive.File, 100)
	var wg sync.WaitGroup
	// The first real worker error, kept even if the run was cancelled
	// before it (cancel then keeps the earlier cause).
	var workerErr firstErr
	for range w.workers {
		wg.Go(func() {
			for f := range jobs {
				if ctx.Err() != nil {
					continue
				}
				if err := fn(ctx, f); err != nil {
					workerErr.set(err)
					cancel(err)
				}
			}
		})
	}
feed:
	for _, f := range files {
		select {
		case jobs <- f:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	cause := context.Cause(ctx)
	switch werr := workerErr.get(); {
	case isStop(cause):
		return cause
	case isStop(werr):
		return werr
	case werr != nil:
		return werr
	}
	return cause
}

func (w *worker) quotaOr(err error) error {
	if stop := stopErr(err); stop != nil {
		return stop
	}
	return err
}

// listOwned lists every non-trashed file and folder the old account owns.
func (s *Syncer) listOwned(ctx context.Context, w *worker) ([]*drive.File, error) {
	var out []*drive.File
	err := s.Src.Files.List().Q("'me' in owners and trashed = false").
		PageSize(1000).Fields("nextPageToken,files("+listFields+")").Context(ctx).
		Pages(ctx, func(page *drive.FileList) error {
			out = append(out, page.Files...)
			w.listed.Store(int64(len(out)))
			w.report(true, false)
			return nil
		})
	if err != nil {
		if stop := stopErr(err); stop != nil {
			return nil, stop
		}
		return nil, fmt.Errorf("listing old Drive: %w", err)
	}
	return out, nil
}

// tree knows each source folder's parent and the copies made so far.
type tree struct {
	root    string
	folders map[string]*drive.File
	mu      sync.Mutex
	dst     map[string]string // source folder ID -> destination folder ID
}

func newTree(root string, files []*drive.File) *tree {
	t := &tree{root: root, folders: map[string]*drive.File{}, dst: map[string]string{}}
	for _, f := range files {
		if f.MimeType == FolderMime {
			t.folders[f.Id] = f
		}
	}
	return t
}

// parentOf is a file's first parent if it is a folder we copy, else "" (the
// file then goes into the top of the copied tree).
func (t *tree) parentOf(f *drive.File) string {
	for _, p := range f.Parents {
		if _, ok := t.folders[p]; ok {
			return p
		}
	}
	return ""
}

func (t *tree) foldersTopDown() []*drive.File {
	depth := map[string]int{}
	var d func(id string, seen map[string]bool) int
	d = func(id string, seen map[string]bool) int {
		if v, ok := depth[id]; ok {
			return v
		}
		if seen[id] {
			return 0 // a cycle should not happen; do not loop
		}
		seen[id] = true
		v := 0
		if p := t.parentOf(t.folders[id]); p != "" {
			v = d(p, seen) + 1
		}
		depth[id] = v
		return v
	}
	var out []*drive.File
	for id, f := range t.folders {
		d(id, map[string]bool{})
		out = append(out, f)
	}
	// Stable order: by depth, then name and ID, so runs behave the same.
	sortFolders(out, depth)
	return out
}

// dstParent returns the destination folder for a source file.
func (t *tree) dstParent(f *drive.File, top string) (string, bool) {
	p := t.parentOf(f)
	if p == "" {
		return top, true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	d, ok := t.dst[p]
	return d, ok
}

func (t *tree) setDst(src, dst string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dst[src] = dst
}

type worker struct {
	s           *Syncer
	cp          *drivecopy.Copier
	runID       int64
	maxAttempts int
	workers     int
	incremental bool

	listed, folders, copied, updated, already, skipped, conflicts, failed, sharesLeft atomic.Int64
	deletedSrc, deletedDst                                                            atomic.Int64
}

func (w *worker) fill(sum *Summary) {
	sum.Listed, sum.Folders = int(w.listed.Load()), int(w.folders.Load())
	sum.Copied, sum.Updated = int(w.copied.Load()), int(w.updated.Load())
	sum.Already, sum.Skipped = int(w.already.Load()), int(w.skipped.Load())
	sum.Conflicts, sum.Failed = int(w.conflicts.Load()), int(w.failed.Load())
	sum.SharesLeft = int(w.sharesLeft.Load())
	sum.DeletedAtSource, sum.DeletedAtDest = int(w.deletedSrc.Load()), int(w.deletedDst.Load())
}

func (w *worker) report(listing, finished bool) {
	if w.s.Progress == nil {
		return
	}
	var sum Summary
	w.fill(&sum)
	w.s.Progress(Progress{
		Listed: sum.Listed, Listing: listing, Folders: sum.Folders, Copied: sum.Copied,
		Updated: sum.Updated, Already: sum.Already, Skipped: sum.Skipped, Failed: sum.Failed,
		Finished: finished,
	})
}

// folder makes sure a source folder has a copy, creating it if needed.
func (w *worker) folder(ctx context.Context, f *drive.File, t *tree) error {
	db := w.s.DB
	it, err := db.Get(ctx, state.Drive, f.Id)
	if err == nil && it.Status == state.StatusDone && it.DstID != "" {
		t.setDst(f.Id, it.DstID)
		w.already.Add(1)
		return nil
	}
	if err != nil && !errors.Is(err, state.ErrNotFound) {
		return err
	}
	parent, ok := t.dstParent(f, w.s.Opt.DstFolder)
	if !ok {
		return w.fail(ctx, f, errors.New("its parent folder could not be created"))
	}
	existing, err := w.cp.FindCopy(ctx, f.Id)
	if err != nil {
		return w.fail(ctx, f, err)
	}
	dstID := ""
	if existing != nil {
		dstID = existing.Id
		w.already.Add(1)
	} else {
		if parent == "" {
			parent = "root"
		}
		created, err := w.s.Dst.Files.Create(&drive.File{
			Name: f.Name, MimeType: FolderMime, Parents: []string{parent},
			AppProperties: map[string]string{drivecopy.PropSrcID: f.Id},
		}).Fields("id").Context(ctx).Do()
		if err != nil {
			// Files inside it fail too, and all are retried next run.
			return w.fail(ctx, f, fmt.Errorf("creating folder %q: %w", f.Name, err))
		}
		dstID = created.Id
		w.folders.Add(1)
		// The folder exists now, so record it even if the run is stopping.
		rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer stop()
		ctx = rctx
		if err := db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventCopied, SrcID: f.Id, Name: f.Name, Detail: "folder"}); err != nil {
			return err
		}
	}
	t.setDst(f.Id, dstID)
	w.report(false, false)
	return db.Put(ctx, state.Item{Service: state.Drive, SrcID: f.Id, DstID: dstID, SrcVersion: f.Name, Status: state.StatusDone})
}

// file copies one file unless it is already recorded.
func (w *worker) file(ctx context.Context, f *drive.File, t *tree) error {
	if ctx.Err() != nil {
		return nil
	}
	db := w.s.DB
	it, err := db.Get(ctx, state.Drive, f.Id)
	switch {
	case errors.Is(err, state.ErrNotFound):
	case err != nil:
		return err
	case it.Status == state.StatusDone && it.SrcVersion != "" && it.SrcVersion != f.ModifiedTime:
		// Edited in the old account since it was copied: CopyTo replaces
		// the copy, or leaves it with a warning if it was edited too.
	case it.Status == state.StatusDone || it.Status == state.StatusSkipped || it.Status == state.StatusConflict:
		w.already.Add(1)
		w.report(false, false)
		return nil
	case it.Status == state.StatusFailed && it.Attempts >= w.maxAttempts:
		// Given up on (counted in Summary.GaveUp); list it in this run too.
		return db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventFailed, SrcID: f.Id, Name: f.Name,
			Detail: "no longer retried after " + strconv.Itoa(it.Attempts) + " attempts: " + it.LastError})
	}

	if why, ok := notCopyable[f.MimeType]; ok {
		w.skipped.Add(1)
		if err := db.Put(ctx, state.Item{Service: state.Drive, SrcID: f.Id, Status: state.StatusSkipped, LastError: why}); err != nil {
			return err
		}
		return db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventSkipped, SrcID: f.Id, Name: f.Name, Detail: why})
	}

	parent, ok := t.dstParent(f, w.s.Opt.DstFolder)
	if !ok {
		// Not a failure of this file: it is tried again, without using up
		// its attempts, once its folder exists.
		return w.blocked(ctx, f, "its folder could not be created")
	}
	res, err := w.copy(ctx, f, parent)
	if err != nil || res == nil {
		return err
	}
	return w.record(ctx, f, res)
}

func joinDetail(a, b string) string {
	if b == "" {
		return a
	}
	return a + "; " + b
}

// record stores a copy result and adds its report line.
func (w *worker) record(ctx context.Context, f *drive.File, res *drivecopy.Result) error {
	item := state.Item{Service: state.Drive, SrcID: f.Id, DstID: res.DestID, SrcVersion: res.SrcModified, Status: state.StatusDone}
	ev := state.Event{Kind: state.EventCopied, SrcID: f.Id, Name: f.Name, Detail: res.Warning}
	switch {
	case res.Conflict:
		item.Status, item.LastError = state.StatusConflict, res.Warning
		ev.Kind = state.EventConflict
		w.conflicts.Add(1)
	case res.Skipped:
		ev.Kind, ev.Detail = state.EventSkipped, "already in the new account"
		w.already.Add(1)
	case res.Replaced:
		ev.Kind = state.EventUpdated
		w.updated.Add(1)
	default:
		if res.Fallback {
			ev.Detail = joinDetail("copied by download and upload", res.Warning)
		}
		w.copied.Add(1)
	}
	// The copy exists now, so record it even if the run is being stopped.
	rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stop()
	if err := w.s.DB.Put(rctx, item); err != nil {
		return err
	}
	if err := w.s.DB.AddEvent(rctx, w.runID, ev); err != nil {
		return err
	}
	w.report(false, false)
	return nil
}

// blocked records a file that could not be tried this run, without counting
// an attempt.
func (w *worker) blocked(ctx context.Context, f *drive.File, why string) error {
	if ctx.Err() != nil {
		return nil
	}
	if err := w.s.DB.Block(ctx, state.Drive, f.Id, why); err != nil {
		return err
	}
	w.failed.Add(1)
	return w.s.DB.AddEvent(ctx, w.runID, state.Event{Kind: state.EventFailed, SrcID: f.Id, Name: f.Name, Detail: why})
}

func (w *worker) fail(ctx context.Context, f *drive.File, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	if stop := stopErr(err); stop != nil {
		return stop
	}
	if _, ferr := w.s.DB.Fail(ctx, state.Drive, f.Id, err); ferr != nil {
		return ferr
	}
	w.failed.Add(1)
	return w.s.DB.AddEvent(ctx, w.runID, state.Event{Kind: state.EventFailed, SrcID: f.Id, Name: f.Name, Detail: err.Error()})
}

// firstErr keeps the first error that is not just the run being cancelled,
// so a cancellation seen by one worker can't hide a real failure in another.
type firstErr struct {
	mu  sync.Mutex
	err error
}

func (e *firstErr) set(err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err == nil {
		e.err = err
	}
}

func (e *firstErr) get() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

// isStop reports whether err is one of the errors that stop the whole run.
func isStop(err error) bool {
	return errors.Is(err, ErrDailyQuota) || errors.Is(err, ErrStorageFull)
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
