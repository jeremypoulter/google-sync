// Package preflight checks, before the first copy, whether the old
// account's data will fit in the new account's storage.
//
// Personal Google accounts have 15 GB free, shared by Gmail, Drive and
// Photos. Google Docs, Sheets and Slides do not count. Running out part way
// is recoverable (the sync stops cleanly), but finding out first is kinder.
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
	// any (Google does not report them separately through this API).
	OldOther int64
	// NewLimit and NewUsage are the new account's storage limit and use.
	NewLimit, NewUsage int64
	// NewUnlimited is true when the new account reports no limit.
	NewUnlimited bool
}

// Measure reads both accounts' storage.
func Measure(ctx context.Context, src, dst *drive.Service) (*Space, error) {
	o, err := src.About.Get().Fields("storageQuota").Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("reading the old account's storage: %w", err)
	}
	n, err := dst.About.Get().Fields("storageQuota").Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("reading the new account's storage: %w", err)
	}
	sp := &Space{}
	if q := o.StorageQuota; q != nil {
		sp.OldDrive = q.UsageInDrive
		sp.OldOther = max(0, q.Usage-q.UsageInDrive-q.UsageInDriveTrash)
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

// Fits reports whether the chosen services fit in the free space.
func (s *Space) Fits(gmail, drive bool) bool {
	return s.NewUnlimited || s.Need(gmail, drive) <= s.Free()
}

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
