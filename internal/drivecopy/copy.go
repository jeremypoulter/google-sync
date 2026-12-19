// Package drivecopy copies Drive files from the old account to the new one.
//
// Ownership cannot move from a Workspace account to a consumer account, so
// each file becomes a new copy owned by the new account:
//
//  1. share the source file to the new account as reader (no email),
//  2. files.copy as the new account (server side; native Docs stay native),
//     tagging the copy with appProperties.srcId,
//  3. remove the temporary share.
//
// If copying is refused for a non-Google file, it falls back to downloading
// from the old account and uploading to the new one.
package drivecopy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
)

// AppProperty keys stored on every copy so the mapping can be rebuilt by
// scanning the destination.
const (
	PropSrcID       = "srcId"
	PropSrcModified = "srcModified"
	// PropSrcMD5 is the source's md5 when the copy was made or last
	// matched, so a later rename of an unchanged source can be told from an
	// edit even if the copy was edited since.
	PropSrcMD5 = "srcMd5"
)

// Result reports what happened to one file.
type Result struct {
	SourceID string
	Name     string
	MimeType string
	DestID   string
	DestLink string
	Skipped  bool // a copy tagged with this srcId already exists and was left alone
	Replaced bool // the source changed and the untouched old copy was replaced
	Fallback bool // copied by download + upload instead of files.copy
	// Warning is set when the source changed but the copy in the new account
	// was edited too, so it was left as it is rather than overwritten.
	Warning string
	// Conflict is true when Warning is about both sides being edited.
	Conflict bool
	// Gone is true when CopyOver found the known copy deleted in the new
	// account; nothing was copied.
	Gone bool
	// SrcModified is the source modifiedTime recorded on the copy: the
	// value after the temporary share was removed, which itself moves it.
	SrcModified string
}

// Copier copies files between two Drive services.
type Copier struct {
	Src, Dst *drive.Service
	// DstEmail is the new account's address, used for the temporary share.
	DstEmail string
	// DstFolder is the destination parent folder ID; empty means My Drive root.
	DstFolder string
	// Sleep is used between retries; tests replace it.
	Sleep func(time.Duration)
	// Shares, if set, records each temporary share durably.
	Shares ShareTracker
}

const srcFields = "id,name,mimeType,modifiedTime,md5Checksum,size,trashed,capabilities(canCopy,canShare,canDownload)"

// Copy copies one file by its source ID into DstFolder.
func (c *Copier) Copy(ctx context.Context, srcID string) (*Result, error) {
	return c.CopyTo(ctx, srcID, c.DstFolder)
}

// CopyTo copies one file by its source ID into the given destination folder
// ("" means My Drive). An existing copy is left where it is.
func (c *Copier) CopyTo(ctx context.Context, srcID, dstFolder string) (*Result, error) {
	return c.CopyOver(ctx, srcID, dstFolder, "")
}

// CopyOver is CopyTo for a file whose copy is known to be knownDstID. If
// that copy has gone from the new account by the time it is looked for,
// nothing is copied and the result has Gone set: the person deleted it, and
// a deleted copy is left deleted.
func (c *Copier) CopyOver(ctx context.Context, srcID, dstFolder, knownDstID string) (res *Result, err error) {
	f, err := c.Src.Files.Get(srcID).Fields(srcFields).SupportsAllDrives(true).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("reading source file %s: %w", srcID, err)
	}
	if f.MimeType == "application/vnd.google-apps.folder" {
		return nil, fmt.Errorf("%q is a folder; the spike copies single files", f.Name)
	}
	res = &Result{SourceID: f.Id, Name: f.Name, MimeType: f.MimeType, SrcModified: f.ModifiedTime}

	existing, err := c.FindCopy(ctx, f.Id)
	if err != nil {
		return nil, err
	}
	if knownDstID != "" && (existing == nil || existing.Id != knownDstID) {
		// Go by the known copy, not whichever tagged copy the search found:
		// an older copy whose trashing failed may still be live after the
		// person deleted the one they kept.
		known, kerr := c.Dst.Files.Get(knownDstID).Fields("id,name,webViewLink,modifiedTime,appProperties,trashed").Context(ctx).Do()
		switch {
		case isStatus(kerr, http.StatusNotFound) || (kerr == nil && known.Trashed):
			res.DestID, res.Skipped, res.Gone = knownDstID, true, true
			return res, nil
		case kerr != nil:
			return nil, fmt.Errorf("checking the known copy %s: %w", knownDstID, kerr)
		}
		existing = known
	}
	var replace *drive.File // old copy to trash once the new one exists
	if existing != nil {
		res.DestID, res.DestLink, res.Skipped = existing.Id, existing.WebViewLink, true
		recorded := existing.AppProperties[PropSrcModified]
		if recorded != "" {
			res.SrcModified = recorded
		}
		switch {
		case recorded == "" || recorded == f.ModifiedTime:
			return res, nil // unchanged (or from before we recorded it)
		case existing.ModifiedTime != recorded:
			// The source was edited, but so was the copy: do not overwrite.
			res.Warning = fmt.Sprintf("%q was edited in the old account and also in the new account, so the new copy was left as it is. Compare them and copy by hand if needed.", f.Name)
			res.Conflict = true
			return res, nil
		}
		// Source edited, copy untouched: make a fresh copy, then trash the old.
		res.Skipped, res.Replaced = false, true
		res.SrcModified = f.ModifiedTime
		replace = existing
	}

	meta := &drive.File{
		Name: f.Name,
		// Copies carry the source's modified time, so "the copy is unmodified"
		// later means its modifiedTime still equals srcModified.
		ModifiedTime: f.ModifiedTime,
		AppProperties: map[string]string{
			PropSrcID:       f.Id,
			PropSrcModified: f.ModifiedTime,
		},
	}
	// Always name the parent: without one, files.copy may put the copy in
	// the source's folder (and inherit its sharing) if the new account can
	// see that folder.
	meta.Parents = []string{"root"}
	if dstFolder != "" {
		meta.Parents = []string{dstFolder}
	}

	// Google Docs have no md5, so note their newest revision before the
	// share: sharing moves the file's modifiedTime but not its revisions',
	// so a different newest revision (or a later time on it, when edits are
	// merged into it) afterwards means someone edited the file mid-copy.
	// If it can't be read, revBefore stays empty and the pre-copy time is
	// kept, so the next run copies the file again rather than miss an edit.
	// srcMd5 is written only once the copy's own md5 is known, so it always
	// names the bytes the copy really holds. A copy without one is safe:
	// it is then compared by its own md5 alone.
	var revBefore, copiedMD5 string
	if f.Md5Checksum == "" {
		revBefore, _ = c.latestRevision(ctx, f.Id)
	}
	permID, created, err := c.share(ctx, f.Id)
	if err != nil {
		return nil, err
	}
	if created {
		defer func() {
			if perr := c.Unshare(ctx, f.Id, permID); perr != nil {
				cleanup := &CleanupError{FileID: f.Id, PermID: permID, Err: perr}
				if err == nil {
					err = cleanup
				} else {
					err = errors.Join(err, cleanup)
				}
				return
			}
			// Sharing and unsharing move the source's modifiedTime forward,
			// so record the value as it is now. Otherwise every later run
			// would think the source had been edited.
			if res != nil && res.DestID != "" && !res.Skipped {
				mod, rerr := c.rerecordModified(ctx, f, revBefore, res.DestID, copiedMD5)
				if rerr != nil && res.Warning == "" {
					res.Warning = fmt.Sprintf("copied, but could not record the source's final modified time, so the next run may copy it again: %v", rerr)
				}
				if rerr == nil {
					res.SrcModified = mod
				}
			}
		}()
	}

	copied, err := c.copyWithRetry(ctx, f.Id, meta)
	if err != nil && isCopyRefused(err) && !strings.HasPrefix(f.MimeType, "application/vnd.google-apps.") {
		copied, err = c.downloadUpload(ctx, f, meta)
		res.Fallback = err == nil
	}
	if err != nil {
		return nil, err
	}
	res.DestID, res.DestLink = copied.Id, copied.WebViewLink
	if f.Md5Checksum != "" {
		copiedMD5 = copied.Md5Checksum
	}
	if !created && copiedMD5 != "" {
		// No share to undo, so no update follows to carry srcMd5. Without it
		// the copy still works, compared by its own md5 alone.
		_ = c.setSrcMD5(ctx, copied.Id, copiedMD5)
	}
	if replace != nil {
		if _, terr := c.Dst.Files.Update(replace.Id, &drive.File{Trashed: true}).Context(ctx).Do(); terr != nil {
			res.Warning = fmt.Sprintf("copied the new version, but could not move the old copy %s to the trash: %v", replace.Id, terr)
		}
	}
	return res, nil
}

// setSrcMD5 records md5, the bytes the copy really holds, as its srcMd5.
func (c *Copier) setSrcMD5(ctx context.Context, destID, md5 string) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, err := c.Dst.Files.Update(destID, &drive.File{AppProperties: map[string]string{PropSrcMD5: md5}}).Context(cctx).Do()
	return err
}

// rerecordModified stores the source's current modifiedTime on the copy, both
// as srcModified and as the copy's own modifiedTime, which keeps "the copy is
// unmodified" meaning modifiedTime == srcModified.
//
// If the content changed while the copy was being made, the value from before
// the copy is kept, so the next run sees the edit and copies it. A change is a
// different md5 for files that have one, or a changed newest revision for
// Google Docs (revBefore, empty if it could not be read, which also keeps the
// pre-copy time).
func (c *Copier) rerecordModified(ctx context.Context, before *drive.File, revBefore, destID, copiedMD5 string) (string, error) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	f, err := c.Src.Files.Get(before.Id).Fields("modifiedTime,md5Checksum").SupportsAllDrives(true).Context(cctx).Do()
	if err != nil {
		if copiedMD5 != "" {
			_ = c.setSrcMD5(ctx, destID, copiedMD5)
		}
		return "", err
	}
	if before.Md5Checksum != "" && (f.Md5Checksum != before.Md5Checksum || copiedMD5 != before.Md5Checksum) {
		// Changed during the copy: keep the old time so the next run looks
		// again, and record the bytes the copy holds.
		if copiedMD5 != "" {
			_ = c.setSrcMD5(ctx, destID, copiedMD5)
		}
		return before.ModifiedTime, nil
	}
	if before.Md5Checksum == "" {
		rev, rerr := c.latestRevision(cctx, before.Id)
		if revBefore == "" || rerr != nil || rev != revBefore {
			return before.ModifiedTime, nil
		}
	}
	props := map[string]string{PropSrcModified: f.ModifiedTime}
	if copiedMD5 != "" {
		props[PropSrcMD5] = copiedMD5
	}
	_, err = c.Dst.Files.Update(destID, &drive.File{
		ModifiedTime:  f.ModifiedTime,
		AppProperties: props,
	}).Context(cctx).Do()
	return f.ModifiedTime, err
}

// latestRevision returns the source file's newest revision as "id@modifiedTime",
// or an error if there is none.
func (c *Copier) latestRevision(ctx context.Context, fileID string) (string, error) {
	var last, page string
	for {
		call := c.Src.Revisions.List(fileID).Fields("nextPageToken,revisions(id,modifiedTime)").PageSize(1000).Context(ctx)
		if page != "" {
			call = call.PageToken(page)
		}
		list, err := call.Do()
		if err != nil {
			return "", err
		}
		if n := len(list.Revisions); n > 0 {
			r := list.Revisions[n-1]
			last = r.Id + "@" + r.ModifiedTime
		}
		if list.NextPageToken == "" {
			if last == "" {
				return "", fmt.Errorf("no revisions listed for %s", fileID)
			}
			return last, nil
		}
		page = list.NextPageToken
	}
}

// FindCopy returns the destination file tagged with srcId, or nil.
func (c *Copier) FindCopy(ctx context.Context, srcID string) (*drive.File, error) {
	q := fmt.Sprintf("appProperties has { key='%s' and value='%s' } and trashed = false", PropSrcID, escapeQuery(srcID))
	list, err := c.Dst.Files.List().Q(q).Fields("files(id,name,webViewLink,modifiedTime,appProperties)").PageSize(1).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("checking destination for existing copy: %w", err)
	}
	if len(list.Files) > 0 {
		return list.Files[0], nil
	}
	return nil, nil
}

// ShareTracker keeps a durable record of temporary shares, written before a
// share is made and removed once it is gone, so a crash in between still
// leaves something to clean up.
type ShareTracker interface {
	IntendShare(ctx context.Context, fileID string) error
	ShareGranted(ctx context.Context, fileID, permID string) error
	ShareRemoved(ctx context.Context, fileID string) error
}

// CleanupError means the file was handled but its temporary share to the new
// account could not be removed. Callers should store FileID and PermID and
// retry with Unshare before trusting later runs.
type CleanupError struct {
	FileID, PermID string
	Err            error
}

func (e *CleanupError) Error() string {
	return fmt.Sprintf("temporary share on %s still in place: %v", e.FileID, e.Err)
}

func (e *CleanupError) Unwrap() error { return e.Err }

// share gives the new account read access to the source file. If the account
// already had access, that permission is reused and created is false, so the
// caller must not remove it.
func (c *Copier) share(ctx context.Context, fileID string) (permID string, created bool, err error) {
	// Read every page: a file's permission list can be longer than one page,
	// and missing an existing grant would make us delete it afterwards.
	var found string
	err = c.Src.Permissions.List(fileID).SupportsAllDrives(true).
		Fields("nextPageToken,permissions(id,type,emailAddress)").
		Pages(ctx, func(page *drive.PermissionList) error {
			for _, p := range page.Permissions {
				if p.Type == "user" && strings.EqualFold(p.EmailAddress, c.DstEmail) {
					found = p.Id
				}
			}
			return nil
		})
	if err != nil {
		return "", false, fmt.Errorf("reading sharing of %s: %w", fileID, err)
	}
	if found != "" {
		return found, false, nil
	}
	if c.Shares != nil {
		if err := c.Shares.IntendShare(ctx, fileID); err != nil {
			return "", false, fmt.Errorf("recording the temporary share on %s: %w", fileID, err)
		}
	}
	p, err := c.Src.Permissions.Create(fileID, &drive.Permission{
		Type:         "user",
		Role:         "reader",
		EmailAddress: c.DstEmail,
	}).SendNotificationEmail(false).SupportsAllDrives(true).Fields("id").Context(ctx).Do()
	if err != nil {
		// Normally nothing was granted; the record is checked again at the
		// start of the next run either way.
		return "", false, fmt.Errorf("sharing file to %s (is sharing outside the domain allowed in the Admin console?): %w", c.DstEmail, err)
	}
	if c.Shares != nil {
		// If this fails the record still names the file, and the next run
		// looks the permission up by the new account's address.
		_ = c.Shares.ShareGranted(context.WithoutCancel(ctx), fileID, p.Id)
	}
	return p.Id, true, nil
}

// Unshare removes a temporary share created by Copy. A 404 on the delete only
// counts as "already removed" if this account can still see the file;
// otherwise the 404 may just mean the wrong account is signed in.
func (c *Copier) Unshare(ctx context.Context, fileID, permID string) error {
	// Use a fresh context so a cancelled run still removes the share.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	err := c.Src.Permissions.Delete(fileID, permID).SupportsAllDrives(true).Context(cctx).Do()
	if err == nil {
		return c.forget(cctx, fileID)
	}
	if isStatus(err, http.StatusNotFound) {
		if _, gerr := c.Src.Files.Get(fileID).Fields("id").SupportsAllDrives(true).Context(cctx).Do(); gerr == nil {
			return c.forget(cctx, fileID) // file visible, permission already gone
		}
		return fmt.Errorf("cannot confirm the temporary share on %s is gone: this account cannot see the file (is it the account that owns it?)", fileID)
	}
	return fmt.Errorf("removing temporary share on %s: %w", fileID, err)
}

func (c *Copier) forget(ctx context.Context, fileID string) error {
	if c.Shares == nil {
		return nil
	}
	if err := c.Shares.ShareRemoved(ctx, fileID); err != nil {
		return fmt.Errorf("the temporary share on %s is gone, but recording that failed: %w", fileID, err)
	}
	return nil
}

// RemoveShareTo removes the new account's access to a source file when the
// permission ID is not known (a run stopped before Drive returned it). It
// is only for files listed in the share record, where any such access was
// made by gmigrate.
func (c *Copier) RemoveShareTo(ctx context.Context, fileID string) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var found string
	err := c.Src.Permissions.List(fileID).SupportsAllDrives(true).
		Fields("nextPageToken,permissions(id,type,emailAddress)").
		Pages(cctx, func(page *drive.PermissionList) error {
			for _, p := range page.Permissions {
				if p.Type == "user" && strings.EqualFold(p.EmailAddress, c.DstEmail) {
					found = p.Id
				}
			}
			return nil
		})
	if err != nil {
		if isStatus(err, http.StatusNotFound) {
			if _, gerr := c.Src.Files.Get(fileID).Fields("id").SupportsAllDrives(true).Context(cctx).Do(); isStatus(gerr, http.StatusNotFound) {
				// The file is gone, so no access to it remains. (Callers
				// have checked the right account is signed in.)
				return c.forget(cctx, fileID)
			}
		}
		return fmt.Errorf("reading sharing of %s: %w", fileID, err)
	}
	if found == "" {
		return c.forget(cctx, fileID)
	}
	return c.Unshare(cctx, fileID, found)
}

// copyWithRetry calls files.copy as the destination, retrying 404s for a
// short while because a brand-new share can take a moment to propagate.
func (c *Copier) copyWithRetry(ctx context.Context, srcID string, meta *drive.File) (*drive.File, error) {
	sleep := c.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	delay := time.Second
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		f, err := c.Dst.Files.Copy(srcID, meta).Fields("id,name,webViewLink,md5Checksum").Context(ctx).Do()
		if err == nil {
			return f, nil
		}
		lastErr = err
		if !isStatus(err, http.StatusNotFound) {
			break
		}
		sleep(delay)
		delay *= 2
	}
	return nil, fmt.Errorf("copying file: %w", lastErr)
}

func (c *Copier) downloadUpload(ctx context.Context, f *drive.File, meta *drive.File) (*drive.File, error) {
	resp, err := c.Src.Files.Get(f.Id).SupportsAllDrives(true).Context(ctx).Download()
	if err != nil {
		return nil, fmt.Errorf("downloading %q: %w", f.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	meta.MimeType = f.MimeType
	out, err := c.Dst.Files.Create(meta).
		Media(resp.Body, googleapi.ContentType(f.MimeType)).
		Fields("id,name,webViewLink,md5Checksum").Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("uploading %q: %w", f.Name, err)
	}
	return out, nil
}

func isStatus(err error, code int) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == code
}

func isCopyRefused(err error) bool {
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) || gerr.Code != http.StatusForbidden {
		return false
	}
	for _, e := range gerr.Errors {
		if e.Reason == "cannotCopyFile" {
			return true
		}
	}
	return false
}

// escapeQuery escapes a value for a Drive query string literal.
func escapeQuery(s string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s)
}
