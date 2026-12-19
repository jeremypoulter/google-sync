package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jeremypoulter/google-sync/internal/fakedrive"
	"github.com/jeremypoulter/google-sync/internal/preflight"
	"github.com/jeremypoulter/google-sync/internal/profile"
	"github.com/jeremypoulter/google-sync/internal/state"
)

const gb = 1_000_000_000

func TestSpaceCheckRefusesDriveWarnsGmail(t *testing.T) {
	src, srcSvc := fakedrive.New(t, "old@family.example", "s")
	dst, dstSvc := fakedrive.New(t, "new@gmail.example", "d")
	// Pooled Workspace storage: usage is the whole organisation's.
	src.SetQuota(fakedrive.Quota{Usage: 100 * gb, UsageInDrive: 8 * gb})
	dst.SetQuota(fakedrive.Quota{Limit: 15 * gb, Usage: 9 * gb})
	ctx := context.Background()
	var out bytes.Buffer
	if err := spaceCheck(ctx, srcSvc, dstSvc, state.Drive, &out); err == nil || !strings.Contains(err.Error(), "--skip-space-check") {
		t.Fatalf("drive: %v", err)
	}
	if err := spaceCheck(ctx, srcSvc, dstSvc, state.Gmail, &out); err != nil || !strings.Contains(out.String(), "WARNING") {
		t.Fatalf("gmail should only warn: %v %q", err, out.String())
	}
}

func TestSaveReportEvenWithoutEvents(t *testing.T) {
	p, err := profile.Open(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(p.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	id, err := db.StartRun(ctx, state.Gmail)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EndRun(ctx, id, state.OutcomeCompleted); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	saveReport(p, db, id, &out)
	path, ok := strings.CutPrefix(strings.TrimSpace(out.String()), "Report: ")
	if !ok {
		t.Fatalf("no report: %q", out.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestCheckOutputIsUncertainOnlyForGmail(t *testing.T) {
	for _, tc := range []struct {
		sp   preflight.Space
		want string
	}{
		{preflight.Space{OldDrive: 5 * gb, OldOther: 95 * gb, NewLimit: 15 * gb, NewUsage: 9 * gb}, "Gmail might not"},
		{preflight.Space{OldDrive: 7 * gb, OldOther: 1 * gb, NewLimit: 15 * gb, NewUsage: 9 * gb}, "Drive alone will NOT fit"},
		{preflight.Space{OldDrive: 1 * gb, OldOther: 1 * gb, NewLimit: 15 * gb, NewUsage: 9 * gb}, "Everything should fit"},
	} {
		var out bytes.Buffer
		printSpace(&out, &tc.sp, "old", "new")
		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("%+v: got %q, want %q", tc.sp, out.String(), tc.want)
		}
	}
}
