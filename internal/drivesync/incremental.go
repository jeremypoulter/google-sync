package drivesync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"

	"github.com/jeremypoulter/google-sync/internal/drivecopy"
	"github.com/jeremypoulter/google-sync/internal/state"
)

// changeFields are the file fields an incremental run needs.
const changeFields = listFields + ",ownedByMe"

// dstFields are the fields read from a copy to decide what to update.
const dstFields = "id,name,parents,modifiedTime,md5Checksum,trashed,appProperties,version"

// incremental applies the old Drive's changes since the cursor:
//   - new files and folders are copied;
//   - a file whose content changed is copied again if its copy is
//     untouched, or left alone with a conflict if both were edited;
//   - renames and moves are mirrored;
//   - deletions and trashing are reported, never mirrored;
//   - copies deleted in the new account are left deleted and reported.
//
// Earlier failures are retried as if they had changed.
func (s *Syncer) incremental(ctx context.Context, w *worker, cursor string) (string, error) {
	changed, next, err := s.readChanges(ctx, w, cursor)
	if err != nil {
		return "", err
	}
	// Retry earlier failures that did not change.
	failed, err := s.DB.Failed(ctx, state.Drive, w.maxAttempts)
	if err != nil {
		return "", err
	}
	for _, it := range failed {
		if _, ok := changed[it.SrcID]; ok {
			continue
		}
		f, err := s.Src.Files.Get(it.SrcID).Fields(changeFields).Context(ctx).Do()
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return "", w.quotaOr(fmt.Errorf("reading old Drive: %w", err))
		}
		changed[f.Id] = &drive.Change{FileId: f.Id, File: f}
	}

	r, err := s.newResolver(ctx, changed)
	if err != nil {
		return "", err
	}
	var folders, files []*drive.File
	for _, c := range changed {
		f := c.File
		switch {
		case c.Removed || f == nil || f.Trashed:
			if err := w.goneAtSource(ctx, c.FileId, f); err != nil {
				return "", err
			}
		case !f.OwnedByMe:
			// Shared with the old account, not owned: not copied in M1.
		case f.MimeType == FolderMime:
			folders = append(folders, f)
		default:
			files = append(files, f)
		}
	}
	// Folders one at a time (parents are created as needed), then files.
	slices.SortFunc(folders, func(a, b *drive.File) int { return compareStr(a.Id, b.Id) })
	for _, f := range folders {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if r.isFailed(f.Id) {
			continue // already recorded while making a subfolder
		}
		_, err := w.ensureFolder(ctx, f, r)
		if err = w.settleFolder(ctx, f, r, err); err != nil && !errors.Is(err, errFolderMissing) {
			return "", err
		}
	}
	slices.SortFunc(files, func(a, b *drive.File) int { return compareStr(a.Id, b.Id) })
	err = w.parallel(ctx, files, func(ctx context.Context, f *drive.File) error {
		return w.changedFile(ctx, f, r)
	})
	return next, err
}

func compareStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// readChanges reads every change since the cursor, keeping the last change
// per file. It returns the token for the next run.
func (s *Syncer) readChanges(ctx context.Context, w *worker, cursor string) (map[string]*drive.Change, string, error) {
	out := map[string]*drive.Change{}
	page := cursor
	for {
		resp, err := s.Src.Changes.List(page).PageSize(1000).IncludeRemoved(true).Spaces("drive").
			RestrictToMyDrive(true).
			Fields("nextPageToken,newStartPageToken,changes(fileId,removed,file(" + changeFields + "))").
			Context(ctx).Do()
		if err != nil {
			return nil, "", w.quotaOr(fmt.Errorf("reading old Drive changes: %w", err))
		}
		for _, c := range resp.Changes {
			if c.FileId != "" {
				out[c.FileId] = c
			}
		}
		w.listed.Store(int64(len(out)))
		w.report(resp.NextPageToken != "", false)
		if resp.NextPageToken == "" {
			return out, resp.NewStartPageToken, nil
		}
		page = resp.NextPageToken
	}
}

// resolver maps source folders to their copies during an incremental run.
type resolver struct {
	srcRoot string
	top     string // destination folder standing for the old My Drive
	changed map[string]*drive.Change
	mu      sync.Mutex
	dst     map[string]string
	failed  map[string]bool // folders that could not be made this run

	// folderMu makes finding or creating folder copies one at a time, so
	// two files in the same new folder cannot both create it. visiting
	// (under folderMu) catches a folder that is inside itself.
	folderMu sync.Mutex
	visiting map[string]bool
}

func (s *Syncer) newResolver(ctx context.Context, changed map[string]*drive.Change) (*resolver, error) {
	root, err := s.Src.Files.Get("root").Fields("id").Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("reading old Drive: %w", err)
	}
	top := s.Opt.DstFolder
	if top == "" {
		d, err := s.Dst.Files.Get("root").Fields("id").Context(ctx).Do()
		if err != nil {
			return nil, fmt.Errorf("reading new Drive: %w", err)
		}
		top = d.Id
	}
	return &resolver{srcRoot: root.Id, top: top, changed: changed, dst: map[string]string{}, failed: map[string]bool{}, visiting: map[string]bool{}}, nil
}

func (r *resolver) cached(src string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.dst[src]
	return d, ok
}

// markFailed notes a folder that could not be made; it reports whether it
// was new.
func (r *resolver) markFailed(src string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed[src] {
		return false
	}
	r.failed[src] = true
	return true
}

func (r *resolver) isFailed(src string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed[src]
}

// errFolderMissing means an item's folder could not be made this run. The
// item is tried again next run without using up its attempts.
var errFolderMissing = errors.New("its folder could not be created")

// folderError is a Drive error while making or updating a folder's copy:
// that folder failed, but the run carries on.
type folderError struct{ err error }

func (e *folderError) Error() string { return e.err.Error() }
func (e *folderError) Unwrap() error { return e.err }

// folderAPIErr wraps a Drive error from a folder step, leaving the daily
// limit to stop the run.
func (w *worker) folderAPIErr(err error) error {
	if err = w.quotaOr(err); errors.Is(err, ErrDailyQuota) {
		return err
	}
	return &folderError{err}
}

// settleFolder records a folder that could not be made, so the run carries
// on without it. It returns errFolderMissing for such a folder, nil if err
// was nil, and otherwise err, which stops the run.
func (w *worker) settleFolder(ctx context.Context, f *drive.File, r *resolver, err error) error {
	var fe *folderError
	switch {
	case errors.As(err, &fe):
		r.markFailed(f.Id)
		if ferr := w.fail(ctx, f, fe.err); ferr != nil {
			return ferr
		}
		return errFolderMissing
	case errors.Is(err, errFolderMissing):
		if r.markFailed(f.Id) {
			if berr := w.blocked(ctx, f, "its parent folder could not be created"); berr != nil {
				return berr
			}
		}
		return errFolderMissing
	}
	return err
}

// parentUnreadable handles a Drive error while looking up the parent folder
// p: the daily limit stops the run; anything else marks p as unavailable for
// this run and returns errFolderMissing (with the cause), so the items in it
// are blocked without using up their own attempts.
func (w *worker) parentUnreadable(r *resolver, p string, err error) error {
	if err = w.quotaOr(err); errors.Is(err, ErrDailyQuota) {
		return err
	}
	r.markFailed(p)
	return fmt.Errorf("%w: %w", errFolderMissing, err)
}

func (r *resolver) set(src, dst string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dst[src] = dst
}

// dstParent is where a source item's copy belongs. Folders are found or
// created on the way if needed, one at a time.
func (w *worker) dstParent(ctx context.Context, f *drive.File, r *resolver) (string, error) {
	if len(f.Parents) == 0 || f.Parents[0] == r.srcRoot {
		return r.top, nil
	}
	if d, ok := r.cached(f.Parents[0]); ok {
		return d, nil
	}
	r.folderMu.Lock()
	defer r.folderMu.Unlock()
	return w.dstParentLocked(ctx, f, r)
}

// ensureFolder makes sure a folder's copy exists; see ensureFolderLocked.
func (w *worker) ensureFolder(ctx context.Context, f *drive.File, r *resolver) (string, error) {
	r.folderMu.Lock()
	defer r.folderMu.Unlock()
	return w.ensureFolderLocked(ctx, f, r)
}

func (w *worker) dstParentLocked(ctx context.Context, f *drive.File, r *resolver) (string, error) {
	if len(f.Parents) == 0 || f.Parents[0] == r.srcRoot {
		return r.top, nil
	}
	p := f.Parents[0]
	if d, ok := r.cached(p); ok {
		return d, nil
	}
	if r.isFailed(p) {
		return "", errFolderMissing
	}
	it, err := w.s.DB.Get(ctx, state.Drive, p)
	if err == nil && it.Status == state.StatusDone && it.DstID != "" {
		if _, inRun := r.changed[p]; !inRun {
			// Check the copy is still there before putting files in it; a
			// deleted or trashed one is made again below.
			cur, gerr := w.s.Dst.Files.Get(it.DstID).Fields("id,trashed").Context(ctx).Do()
			switch {
			case gerr == nil && !cur.Trashed:
				r.set(p, it.DstID)
				return it.DstID, nil
			case gerr != nil && !isNotFound(gerr):
				return "", w.parentUnreadable(r, p, fmt.Errorf("reading new Drive: %w", gerr))
			}
		}
	}
	if err != nil && !errors.Is(err, state.ErrNotFound) {
		return "", err
	}
	var pf *drive.File
	if c, ok := r.changed[p]; ok && c.File != nil {
		pf = c.File
	} else {
		pf, err = w.s.Src.Files.Get(p).Fields(changeFields).Context(ctx).Do()
		if isNotFound(err) {
			return r.top, nil
		}
		if err != nil {
			return "", w.parentUnreadable(r, p, fmt.Errorf("reading old Drive: %w", err))
		}
	}
	if pf.MimeType != FolderMime || !pf.OwnedByMe || pf.Trashed {
		return r.top, nil // a folder we do not copy: put the item at the top
	}
	d, err := w.ensureFolderLocked(ctx, pf, r)
	if err != nil {
		return "", w.settleFolder(ctx, pf, r, err)
	}
	return d, nil
}

// ensureFolderLocked makes sure a folder's copy exists, with the source's
// name and in the right place, and returns its ID. A copy deleted in the new
// account is created again: folders hold no content of their own. The
// caller holds r.folderMu.
func (w *worker) ensureFolderLocked(ctx context.Context, f *drive.File, r *resolver) (string, error) {
	if d, ok := r.cached(f.Id); ok {
		return d, nil
	}
	if r.isFailed(f.Id) {
		return "", errFolderMissing
	}
	if r.visiting[f.Id] {
		return "", &folderError{fmt.Errorf("folder %q is inside itself in the change log; trying again next run", f.Name)}
	}
	r.visiting[f.Id] = true
	defer delete(r.visiting, f.Id)
	db := w.s.DB
	it, err := db.Get(ctx, state.Drive, f.Id)
	if err != nil && !errors.Is(err, state.ErrNotFound) {
		return "", err
	}
	if err == nil && it.Status == state.StatusFailed && it.Attempts >= w.maxAttempts {
		// Given up on (counted in Summary.GaveUp): don't try it again for
		// a file inside it, which waits without using its attempts.
		r.markFailed(f.Id)
		return "", errFolderMissing
	}
	parent, err := w.dstParentLocked(ctx, f, r)
	if err != nil {
		return "", err
	}
	var cur *drive.File
	it, err = db.Get(ctx, state.Drive, f.Id)
	switch {
	case err == nil && it.DstID != "":
		cur, err = w.s.Dst.Files.Get(it.DstID).Fields(dstFields).Context(ctx).Do()
		if isNotFound(err) || (err == nil && cur.Trashed) {
			cur, err = nil, nil
		}
		if err != nil {
			return "", w.folderAPIErr(fmt.Errorf("reading new Drive: %w", err))
		}
	case err != nil && !errors.Is(err, state.ErrNotFound):
		return "", err
	}
	if cur == nil {
		if cur, err = w.cp.FindCopy(ctx, f.Id); err != nil {
			return "", w.folderAPIErr(err)
		}
	}
	if cur == nil {
		created, err := w.s.Dst.Files.Create(&drive.File{
			Name: f.Name, MimeType: FolderMime, Parents: []string{parent},
			AppProperties: map[string]string{drivecopy.PropSrcID: f.Id},
		}).Fields("id").Context(ctx).Do()
		if err != nil {
			return "", w.folderAPIErr(fmt.Errorf("creating folder %q: %w", f.Name, err))
		}
		w.folders.Add(1)
		// The folder exists now, so record it even if the run is stopping.
		rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer stop()
		ctx = rctx
		if err := db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventCopied, SrcID: f.Id, Name: f.Name, Detail: "folder"}); err != nil {
			return "", err
		}
		cur = created
	} else if moved, err := w.place(ctx, nil, cur, f.Name, parent, "", ""); err != nil {
		if errors.Is(err, ErrDailyQuota) {
			return "", err
		}
		return "", &folderError{err}
	} else if moved != "" {
		w.updated.Add(1)
		if err := db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventUpdated, SrcID: f.Id, Name: f.Name, Detail: moved}); err != nil {
			return "", err
		}
	}
	r.set(f.Id, cur.Id)
	return cur.Id, db.Put(ctx, state.Item{Service: state.Drive, SrcID: f.Id, DstID: cur.Id, SrcVersion: f.Name, Status: state.StatusDone})
}

// place renames and moves a copy to match the source. If srcModified is
// set, the copy's modifiedTime and srcModified are set to it in the same
// update, so an untouched copy still counts as untouched. It returns a
// description of what changed, or "".
//
// Drive has no conditional update, so when srcModified is set the update
// first records it as pending (see pendingMark), which counts as edited.
// Only if the copy did not change between reading cur and that update
// (same md5, or for Google Docs a version moved by just this update) is a
// second update made to record it clean. If that second update fails, the
// item is tried again and settlePending finishes it; if the copy was
// edited, the pending mark never matches and the edit still counts.
func (w *worker) place(ctx context.Context, it *state.Item, cur *drive.File, name, parent, srcModified, srcMD5 string) (string, error) {
	var what []string
	patch := &drive.File{}
	if cur.Name != name {
		patch.Name = name
		what = append(what, fmt.Sprintf("renamed from %q", cur.Name))
	}
	call := w.s.Dst.Files.Update(cur.Id, patch).Fields("id,md5Checksum,version")
	if !slices.Contains(cur.Parents, parent) {
		call = call.AddParents(parent)
		if len(cur.Parents) > 0 {
			call = call.RemoveParents(joinComma(cur.Parents))
		}
		what = append(what, "moved")
	}
	if len(what) == 0 && (srcModified == "" || srcModified == cur.AppProperties[drivecopy.PropSrcModified]) {
		return "", nil
	}
	if srcModified != "" {
		patch.ModifiedTime = srcModified
		patch.AppProperties = map[string]string{drivecopy.PropSrcModified: pendingStamp(srcModified, cur.Version+1)}
		if srcMD5 != "" {
			patch.AppProperties[drivecopy.PropSrcMD5] = srcMD5
		}
	}
	after, err := call.Context(ctx).Do()
	if err != nil {
		return "", w.quotaOr(fmt.Errorf("updating %q in the new account: %w", name, err))
	}
	if srcModified != "" && !editedMeanwhile(cur, after) {
		if err := w.recordClean(ctx, it, after, name, srcModified); err != nil {
			return "", err
		}
	}
	return joinWords(what), nil
}

// pendingMark starts srcModified on a copy while place updates it:
// "pending-<srcModified>@<version>", where version is the copy's version
// once that update alone has been applied. It never equals a modifiedTime,
// so the copy counts as edited, unless settlePending finds the copy still
// at that version and time, which means nothing else touched it.
const pendingMark = "pending-"

func pendingStamp(srcModified string, version int64) string {
	return pendingMark + srcModified + "@" + strconv.FormatInt(version, 10)
}

// settlePending records a copy left pending by an interrupted place as up
// to date if nothing else changed it since; otherwise the mark stays and
// the copy counts as edited.
func (w *worker) settlePending(ctx context.Context, it *state.Item, cur *drive.File) error {
	rest, ok := strings.CutPrefix(cur.AppProperties[drivecopy.PropSrcModified], pendingMark)
	if !ok {
		return nil
	}
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return nil
	}
	srcModified := rest[:at]
	v, err := strconv.ParseInt(rest[at+1:], 10, 64)
	if err != nil || v != cur.Version || cur.ModifiedTime != srcModified {
		return nil
	}
	if err := w.recordClean(ctx, it, cur, cur.Name, srcModified); err != nil {
		return err
	}
	cur.AppProperties[drivecopy.PropSrcModified] = srcModified
	return nil
}

// recordClean records a copy, last seen as prev, as up to date with
// srcModified. Drive has no conditional update, so the update's answer is
// checked: if the copy was edited just before it (another md5, or a version
// moved by more than this update), the copy is marked as edited again.
//
// So that an update applied with its answer lost is still checked, the
// version the copy will have after it alone is saved in the item's state
// first (DstVersion "clean@<version>"); checkClean compares it on retry.
func (w *worker) recordClean(ctx context.Context, it *state.Item, prev *drive.File, name, srcModified string) error {
	if it != nil {
		it.DstVersion = cleanPrefix + strconv.FormatInt(prev.Version+1, 10)
		if err := w.s.DB.Put(ctx, *it); err != nil {
			return err
		}
	}
	after, err := w.s.Dst.Files.Update(prev.Id, &drive.File{
		ModifiedTime:  srcModified,
		AppProperties: map[string]string{drivecopy.PropSrcModified: srcModified},
	}).Fields("id,md5Checksum,version").Context(ctx).Do()
	if err != nil {
		// Not applied, or applied unseen: the pending mark stays, or the
		// retry's settlePending checks the version again.
		return w.quotaOr(fmt.Errorf("recording %q as up to date in the new account: %w", name, err))
	}
	if editedMeanwhile(prev, after) {
		return w.markEdited(ctx, prev.Id, name, srcModified)
	}
	if it != nil {
		it.DstVersion = "" // the caller saves the item
	}
	return nil
}

// cleanPrefix starts DstVersion while recordClean's update is in flight.
const cleanPrefix = "clean@"

// checkClean finishes a recordClean whose update may have been applied
// unseen: a copy now past the saved version was edited around that update,
// so it is treated as edited (DstVersion dstEdited); otherwise the saved
// version is dropped.
func checkClean(it *state.Item, cur *drive.File) {
	rest, ok := strings.CutPrefix(it.DstVersion, cleanPrefix)
	if !ok {
		return
	}
	v, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || cur.Version > v {
		it.DstVersion = dstEdited
		return
	}
	it.DstVersion = ""
}

// editedMark starts srcModified on a copy found edited while it was being
// recorded as up to date; it never equals a modifiedTime.
const editedMark = "edited-"

// dstEdited in an item's DstVersion means its copy was edited but marking
// it so in the new account failed; the mark is tried again before
// anything else is done with the copy.
const dstEdited = "edited"

// errMarkFailed means a copy is known to be edited but could not be marked.
var errMarkFailed = errors.New("could not mark the copy as edited")

// markEdited sets srcModified apart from the copy's modifiedTime, so the copy
// counts as edited. It changes nothing else, so it is safe whatever
// happens to the copy at the same time.
func (w *worker) markEdited(ctx context.Context, id, name, srcModified string) error {
	if _, err := w.s.Dst.Files.Update(id, &drive.File{
		AppProperties: map[string]string{drivecopy.PropSrcModified: editedMark + srcModified},
	}).Fields("id").Context(ctx).Do(); err != nil {
		return fmt.Errorf("%w %q in the new account: %w", errMarkFailed, name, w.quotaOr(err))
	}
	return nil
}

// failCopy records a failure on an item with a copy, keeping in the state
// that the copy is edited if marking it in the new account failed.
func (w *worker) failCopy(ctx context.Context, f *drive.File, it *state.Item, err error) error {
	if errors.Is(err, errMarkFailed) && it.DstVersion != dstEdited {
		it.DstVersion = dstEdited
		if perr := w.s.DB.Put(ctx, *it); perr != nil {
			return perr
		}
	}
	return w.fail(ctx, f, err)
}

// editedMeanwhile reports whether the copy changed between reading before
// and the update that returned after.
func editedMeanwhile(before, after *drive.File) bool {
	if before.Md5Checksum != "" || after.Md5Checksum != "" {
		return before.Md5Checksum != after.Md5Checksum
	}
	// Google Docs have no md5. Our update moves the version once; any more
	// means another change too. If Drive ever counts one update as more,
	// this errs towards reporting a conflict, never towards overwriting.
	return before.Version != 0 && after.Version > before.Version+1
}

// changedFile handles one changed (or new) source file.
func (w *worker) changedFile(ctx context.Context, f *drive.File, r *resolver) error {
	db := w.s.DB
	it, err := db.Get(ctx, state.Drive, f.Id)
	switch {
	case errors.Is(err, state.ErrNotFound):
		it = nil
	case err != nil:
		return err
	case it.Status == state.StatusFailed && it.Attempts >= w.maxAttempts:
		return nil
	case it.Status == state.StatusSkipped && it.DstID == "":
		w.already.Add(1) // not copyable; reported when first seen
		return nil
	}
	if why, ok := notCopyable[f.MimeType]; ok && it == nil {
		w.skipped.Add(1)
		if err := db.Put(ctx, state.Item{Service: state.Drive, SrcID: f.Id, Status: state.StatusSkipped, LastError: why}); err != nil {
			return err
		}
		return db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventSkipped, SrcID: f.Id, Name: f.Name, Detail: why})
	}
	parent, err := w.dstParent(ctx, f, r)
	if errors.Is(err, errFolderMissing) {
		// Not a failure of this file: it is tried again, without using up
		// its attempts, once its folder exists.
		return w.blocked(ctx, f, err.Error())
	}
	if errors.Is(err, ErrDailyQuota) {
		return err
	}
	if err != nil {
		return w.fail(ctx, f, err)
	}

	if it == nil || it.DstID == "" {
		return w.copyNew(ctx, f, parent)
	}

	cur, err := w.s.Dst.Files.Get(it.DstID).Fields(dstFields).Context(ctx).Do()
	if isNotFound(err) || (err == nil && cur.Trashed) {
		// Deleted in the new account by the person: leave it deleted.
		if it.Status == state.StatusSkipped {
			w.already.Add(1)
			return nil
		}
		return w.leftDeleted(ctx, f, it)
	}
	if err != nil {
		return w.fail(ctx, f, err)
	}
	checkClean(it, cur)
	if it.DstVersion == dstEdited {
		// Known edited, but the mark in the new account failed last time.
		if err := w.markEdited(ctx, cur.Id, cur.Name, cur.AppProperties[drivecopy.PropSrcModified]); err != nil {
			return w.failCopy(ctx, f, it, err)
		}
		if cur.AppProperties == nil {
			cur.AppProperties = map[string]string{}
		}
		cur.AppProperties[drivecopy.PropSrcModified] = editedMark + cur.AppProperties[drivecopy.PropSrcModified]
		it.DstVersion = ""
		if err := db.Put(ctx, *it); err != nil {
			return err
		}
	}
	if err := w.settlePending(ctx, it, cur); err != nil {
		return w.failCopy(ctx, f, it, err)
	}

	// Same content as the copy, or as the source was when last synced
	// (srcMd5): then only a rename or move is left to mirror, even if the
	// copy itself was edited since.
	sameContent := f.ModifiedTime == it.SrcVersion ||
		(f.Md5Checksum != "" && (f.Md5Checksum == cur.Md5Checksum ||
			f.Md5Checksum == cur.AppProperties[drivecopy.PropSrcMD5]))
	if !sameContent {
		// Content changed: CopyOver re-copies an untouched copy into the
		// right folder with the new name, or reports a conflict.
		res, err := w.copyOver(ctx, f, parent, it.DstID)
		if err != nil || res == nil {
			return err
		}
		if res.Gone {
			return w.leftDeleted(ctx, f, it)
		}
		return w.record(ctx, f, res)
	}

	// Same content: mirror a rename or move, and keep srcModified current
	// on an untouched copy so later edits are judged correctly.
	untouched := cur.ModifiedTime == cur.AppProperties[drivecopy.PropSrcModified]
	stamp := ""
	if untouched {
		stamp = f.ModifiedTime
	}
	what, err := w.place(ctx, it, cur, f.Name, parent, stamp, f.Md5Checksum)
	if err != nil {
		return w.failCopy(ctx, f, it, err)
	}
	it.SrcVersion, it.Status, it.LastError = f.ModifiedTime, state.StatusDone, ""
	if err := db.Put(ctx, *it); err != nil {
		return err
	}
	if what == "" {
		w.already.Add(1)
		w.report(false, false)
		return nil
	}
	w.updated.Add(1)
	w.report(false, false)
	return db.AddEvent(ctx, w.runID, state.Event{Kind: state.EventUpdated, SrcID: f.Id, Name: f.Name, Detail: what})
}

func (w *worker) copyNew(ctx context.Context, f *drive.File, parent string) error {
	res, err := w.copy(ctx, f, parent)
	if err != nil || res == nil {
		return err
	}
	return w.record(ctx, f, res)
}

// leftDeleted reports a copy the person deleted in the new account, which
// is left deleted.
func (w *worker) leftDeleted(ctx context.Context, f *drive.File, it *state.Item) error {
	w.deletedDst.Add(1)
	// The warning first: if saving the status then fails, the change is
	// read again and warned about twice, rather than never.
	if err := w.s.DB.AddEvent(ctx, w.runID, state.Event{Kind: state.EventWarning, SrcID: f.Id, Name: f.Name,
		Detail: "changed in the old account, but its copy was deleted in the new account; left deleted"}); err != nil {
		return err
	}
	it.Status, it.LastError = state.StatusSkipped, "deleted in the new account"
	return w.s.DB.Put(ctx, *it)
}

// copy runs CopyTo and counts a share left behind. A nil result with a nil
// error means the failure was recorded.
func (w *worker) copy(ctx context.Context, f *drive.File, parent string) (*drivecopy.Result, error) {
	return w.copyOver(ctx, f, parent, "")
}

// copyOver is copy for a file whose copy is known to be knownDstID; see
// drivecopy.Copier.CopyOver.
func (w *worker) copyOver(ctx context.Context, f *drive.File, parent, knownDstID string) (*drivecopy.Result, error) {
	res, err := w.cp.CopyOver(ctx, f.Id, parent, knownDstID)
	var cleanup *drivecopy.CleanupError
	if errors.As(err, &cleanup) {
		// The share is in the state's share record, and the next run
		// removes it before copying anything.
		w.sharesLeft.Add(1)
		if res != nil && res.DestID != "" {
			return res, nil
		}
	}
	if err != nil {
		return nil, w.fail(ctx, f, err)
	}
	return res, nil
}

// goneAtSource reports a copied item deleted or trashed in the old account.
func (w *worker) goneAtSource(ctx context.Context, id string, f *drive.File) error {
	it, err := w.s.DB.Get(ctx, state.Drive, id)
	if errors.Is(err, state.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// Anything with a copy, including one whose later update failed; not
	// a copy already reported as gone (the change can be read twice if a
	// run stops), nor one deleted in the new account.
	if it.DstID == "" || it.Status == state.StatusSkipped || it.LastError == goneMarker {
		return nil
	}
	name := ""
	if f != nil {
		name = f.Name
	}
	w.deletedSrc.Add(1)
	if err := w.s.DB.AddEvent(ctx, w.runID, state.Event{Kind: state.EventDeleted, SrcID: id, Name: name,
		Detail: "deleted or trashed in the old account; kept in the new one"}); err != nil {
		return err
	}
	// Mark it reported; copying or updating it again clears the mark.
	it.LastError = goneMarker
	return w.s.DB.Put(ctx, *it)
}

// goneMarker in an item's LastError means its deletion at the source was
// already reported.
const goneMarker = "deleted or trashed in the old account"

func isNotFound(err error) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == http.StatusNotFound
}

func joinComma(s []string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += ","
		}
		out += v
	}
	return out
}

func joinWords(s []string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += " and "
		}
		out += v
	}
	return out
}
