// Package preflight checks, before the first copy, whether the old
// account's data will fit in the new account's storage.
//
// Personal Google accounts have 15 GB free, shared by Gmail, Drive and
// Photos. Google Docs, Sheets and Slides count too once created or edited
// after 1 June 2021, which every copy is. Running out part way is
// recoverable (the sync stops cleanly), but finding out first is kinder.
package preflight

import (
	"context"
	"fmt"

	"google.golang.org/api/drive/v3"
)

// Space is what the two accounts report.
type Space struct {
	// OldDrive is the old account's Drive usage, excluding its trash.
	OldDrive int64
	// OldOther is the rest of the old account's usage: Gmail, and Photos if
	// any (Google does not report them separately through this API). For a
	// Workspace account with pooled storage Google reports the whole
	// organisation's usage, so this is only an upper bound; see Fits.
	OldOther int64
	// OldEmail and NewEmail are the accounts Google answered for.
	OldEmail, NewEmail string
	// NewLimit and NewUsage are the new account's storage limit and use.
	NewLimit, NewUsage int64
	// NewUnlimited is true when the new account reports no limit.
	NewUnlimited bool
}

// Measure reads both accounts' storage.
func Measure(ctx context.Context, src, dst *drive.Service) (*Space, error) {
	o, err := src.About.Get().Fields("storageQuota,user(emailAddress)").Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("reading the old account's storage: %w", err)
	}
	n, err := dst.About.Get().Fields("storageQuota,user(emailAddress)").Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("reading the new account's storage: %w", err)
	}
	sp := &Space{}
	if o.User != nil {
		sp.OldEmail = o.User.EmailAddress
	}
	if n.User != nil {
		sp.NewEmail = n.User.EmailAddress
	}
	if q := o.StorageQuota; q != nil {
		// usageInDrive includes the trash, which is not copied; usage
		// includes all of Drive, trash too.
		sp.OldDrive = max(0, q.UsageInDrive-q.UsageInDriveTrash)
		sp.OldOther = max(0, q.Usage-q.UsageInDrive)
	}
	if q := n.StorageQuota; q != nil {
		sp.NewLimit, sp.NewUsage = q.Limit, q.Usage
		sp.NewUnlimited = q.Limit == 0
	}
	return sp, nil
}

// Free is the new account's free space (0 if full; meaningless if
// unlimited).
func (s *Space) Free() int64 { return max(0, s.NewLimit-s.NewUsage) }

// Need is how much space copying the chosen services needs.
func (s *Space) Need(gmail, drive bool) int64 {
	var n int64
	if gmail {
		n += s.OldOther
	}
	if drive {
		n += s.OldDrive
	}
	return n
}

// Fits reports whether the chosen services fit in the free space. Gmail's
// share is only an upper bound (see OldOther), so callers should refuse to
// start only on SurelyTooBig.
func (s *Space) Fits(gmail, drive bool) bool {
	return s.NewUnlimited || s.Need(gmail, drive) <= s.Free()
}

// SurelyTooBig reports whether the chosen services clearly do not fit:
// Drive alone, whose usage is the account's own, is more than the free
// space. Gmail is not counted, because its estimate can include other
// people's usage in a Workspace organisation.
func (s *Space) SurelyTooBig(drive bool) bool {
	return drive && !s.Fits(false, true)
}

// Verdict says in a sentence whether everything will fit.
func (s *Space) Verdict() string {
	switch {
	case s.Fits(true, true):
		return "Everything should fit."
	case s.SurelyTooBig(true):
		return "Drive alone will NOT fit. Free up space in the old account or add Google One storage to the new one."
	}
	// Only the Gmail figure, an upper bound, is over the free space.
	return "Drive fits, but Gmail might not: Google's Gmail figure is an upper bound, so it may still fit. " +
		"If the new account fills up, the sync stops and says so."
}

// Caveat is what the storage figures leave out, for showing with them.
const Caveat = "Copies of Google Docs, Sheets and Slides use storage in the new account, even old ones that did not count in the old account. Photos are counted here but not copied until M3."

// Bytes formats a size for people, e.g. "12.3 GB".
func Bytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}
