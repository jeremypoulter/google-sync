package seed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"

	"github.com/jeremypoulter/google-sync/internal/gmailcopy"
	"github.com/jeremypoulter/google-sync/internal/retry"
)

// PropSeedID is the appProperties key that marks a seeded Drive file, so a
// second run finds it rather than making another.
const PropSeedID = "seedId"

// Result counts what a run did.
type Result struct{ Added, Already, Failed int }

func (r *Result) done(out io.Writer, id, name, googleID string, existed bool) {
	what := "added"
	if existed {
		what = "already there"
		r.Already++
	} else {
		r.Added++
	}
	fmt.Fprintf(out, "  %-15s %-14s %s  %s\n", id, what, googleID, name)
}

// fail reports a failed item. It returns an error if there is no point in
// trying the rest.
func (r *Result) fail(ctx context.Context, out io.Writer, id, name string, err error) error {
	if ctx.Err() != nil || retry.IsDailyQuota(err) {
		return fmt.Errorf("%s: %w", id, err)
	}
	r.Failed++
	fmt.Fprintf(out, "  %-15s %-14s %s: %v\n", id, "FAILED", name, err)
	return nil
}

// Gmail adds the emails to account's mailbox, leaving alone any that are
// already there. Nothing is sent. read needs gmail.readonly; write needs
// gmail.insert and gmail.labels, and must be the same account.
func Gmail(ctx context.Context, read, write *gmail.Service, account string, attachment int64, out io.Writer) (*Result, error) {
	res := &Result{}
	labels, err := listLabels(ctx, read)
	if err != nil {
		return res, err
	}
	threads := map[string]string{}  // email ID -> Gmail thread ID
	before := map[string][]string{} // email ID -> Message-IDs up to and including it
	for _, e := range Emails(attachment) {
		existed, m, err := addEmail(ctx, read, write, account, e, labels, threads[e.ReplyTo], before[e.ReplyTo])
		if err != nil {
			if err := res.fail(ctx, out, e.ID, e.Subject, err); err != nil {
				return res, err
			}
			continue
		}
		threads[e.ID] = m.ThreadId
		before[e.ID] = append(append([]string{}, before[e.ReplyTo]...), e.MessageID())
		res.done(out, e.ID, e.Subject, m.Id, existed)
	}
	return res, nil
}

func addEmail(ctx context.Context, read, write *gmail.Service, account string, e Email, labels map[string]string, thread string, before []string) (existed bool, _ *gmail.Message, _ error) {
	if e.ReplyTo != "" && thread == "" {
		return false, nil, fmt.Errorf("%s, which it answers, is missing", e.ReplyTo)
	}
	found, err := read.Users.Messages.List("me").Q(gmailcopy.RFC822Query(e.MessageID())).
		IncludeSpamTrash(true).MaxResults(1).Context(ctx).Do()
	if err != nil {
		return false, nil, fmt.Errorf("looking for it: %w", err)
	}
	if len(found.Messages) > 0 {
		return true, found.Messages[0], nil
	}
	ids, err := labelIDs(ctx, write, labels, e.Labels)
	if err != nil {
		return false, nil, err
	}
	m, err := write.Users.Messages.Insert("me", &gmail.Message{LabelIds: ids, ThreadId: thread}).
		InternalDateSource("dateHeader").
		Media(bytes.NewReader(e.Raw(account, before)), googleapi.ContentType("message/rfc822")).
		Context(ctx).Do()
	return false, m, err
}

// listLabels returns the mailbox's labels by name. A system label's name is
// its ID.
func listLabels(ctx context.Context, svc *gmail.Service) (map[string]string, error) {
	list, err := svc.Users.Labels.List("me").Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("listing labels: %w", err)
	}
	labels := map[string]string{}
	for _, l := range list.Labels {
		if l.Type == "system" {
			labels[l.Id] = l.Id
		} else {
			labels[l.Name] = l.Id
		}
	}
	return labels, nil
}

// labelIDs looks up label names, creating the missing ones and, as the
// Gmail website does, the labels they are nested in.
func labelIDs(ctx context.Context, svc *gmail.Service, labels map[string]string, names []string) ([]string, error) {
	var ids []string
	for _, name := range names {
		parts := strings.Split(name, "/")
		for i := range parts {
			n := strings.Join(parts[:i+1], "/")
			if labels[n] != "" {
				continue
			}
			l, err := svc.Users.Labels.Create("me", &gmail.Label{
				Name: n, LabelListVisibility: "labelShow", MessageListVisibility: "show",
			}).Context(ctx).Do()
			if err != nil {
				return nil, fmt.Errorf("creating label %q: %w", n, err)
			}
			labels[n] = l.Id
		}
		ids = append(ids, labels[name])
	}
	return ids, nil
}

// Drive adds the files to an account's My Drive, leaving alone any that are
// already there. The D13 file is shared with shareWith, without an email.
func Drive(ctx context.Context, svc *drive.Service, shareWith string, largeFile int64, out io.Writer) (*Result, error) {
	res := &Result{}
	made := map[string]string{} // file ID -> Drive ID
	for _, f := range Files(largeFile) {
		existed, id, err := addFile(ctx, svc, f, made, shareWith)
		if err != nil {
			if err := res.fail(ctx, out, f.ID, f.Name, err); err != nil {
				return res, err
			}
			continue
		}
		made[f.ID] = id
		res.done(out, f.ID, f.Name, id, existed)
	}
	return res, nil
}

func addFile(ctx context.Context, svc *drive.Service, f File, made map[string]string, shareWith string) (existed bool, id string, _ error) {
	for _, needs := range []string{f.Parent, f.Target} {
		if needs != "" && made[needs] == "" {
			return false, "", fmt.Errorf("%s, which it needs, is missing", needs)
		}
	}
	q := fmt.Sprintf("appProperties has { key='%s' and value='%s' } and 'me' in owners", PropSeedID, f.ID)
	if !f.Trashed {
		q += " and trashed = false"
	}
	found, err := svc.Files.List().Q(q).PageSize(1).Fields("files(id,trashed)").Context(ctx).Do()
	if err != nil {
		return false, "", fmt.Errorf("looking for it: %w", err)
	}
	var file *drive.File
	if len(found.Files) > 0 {
		file, existed = found.Files[0], true
	} else if file, err = createFile(ctx, svc, f, made); err != nil {
		return false, "", err
	}
	// Checked for files that were already there too: an earlier run may
	// have stopped between creating the file and this.
	if f.Shared {
		if err := share(ctx, svc, file.Id, shareWith); err != nil {
			return false, "", err
		}
	}
	if f.Trashed && !file.Trashed {
		if _, err := svc.Files.Update(file.Id, &drive.File{Trashed: true}).Context(ctx).Do(); err != nil {
			return false, "", fmt.Errorf("moving it to the trash: %w", err)
		}
	}
	return existed, file.Id, nil
}

func createFile(ctx context.Context, svc *drive.Service, f File, made map[string]string) (*drive.File, error) {
	meta := &drive.File{Name: f.Name, MimeType: f.Type, AppProperties: map[string]string{PropSeedID: f.ID}}
	if f.Parent != "" {
		meta.Parents = []string{made[f.Parent]}
	}
	if f.Target != "" {
		meta.ShortcutDetails = &drive.FileShortcutDetails{TargetId: made[f.Target]}
	}
	call := svc.Files.Create(meta).Fields("id,trashed").Context(ctx)
	if f.Content != nil {
		upload := f.Upload
		if upload == "" {
			upload = f.Type
		}
		call = call.Media(f.Content(), googleapi.ContentType(upload))
	}
	return call.Do()
}

func share(ctx context.Context, svc *drive.Service, fileID, email string) error {
	if email == "" {
		return errors.New("no account to share it with")
	}
	shared := false
	err := svc.Permissions.List(fileID).Fields("nextPageToken,permissions(id,type,emailAddress)").
		Pages(ctx, func(l *drive.PermissionList) error {
			for _, p := range l.Permissions {
				shared = shared || p.Type == "user" && strings.EqualFold(p.EmailAddress, email)
			}
			return nil
		})
	if err != nil {
		return fmt.Errorf("reading its sharing: %w", err)
	}
	if shared {
		return nil
	}
	_, err = svc.Permissions.Create(fileID, &drive.Permission{Type: "user", Role: "reader", EmailAddress: email}).
		SendNotificationEmail(false).Fields("id").Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("sharing it with %s: %w", email, err)
	}
	return nil
}
