package preflight

import (
	"context"
	"testing"

	"github.com/jeremypoulter/google-sync/internal/fakedrive"
)

const gb = 1_000_000_000

func TestMeasureAndFit(t *testing.T) {
	src, srcSvc := fakedrive.New(t, "old@family.example", "s")
	dst, dstSvc := fakedrive.New(t, "new@gmail.example", "d")
	src.SetQuota(fakedrive.Quota{Usage: 9 * gb, UsageInDrive: 5 * gb, UsageInDriveTrash: 1 * gb})
	dst.SetQuota(fakedrive.Quota{Limit: 15 * gb, Usage: 2 * gb})

	sp, err := Measure(context.Background(), srcSvc, dstSvc)
	if err != nil {
		t.Fatal(err)
	}
	if sp.OldDrive != 4*gb || sp.OldOther != 4*gb || sp.Free() != 13*gb || sp.NewUnlimited || sp.OldEmail != "old@family.example" || sp.NewEmail != "new@gmail.example" {
		t.Fatalf("%+v", sp)
	}
	if !sp.Fits(true, true) || sp.Need(true, true) != 8*gb {
		t.Fatal("8 GB should fit in 13 GB")
	}
	dst.SetQuota(fakedrive.Quota{Limit: 15 * gb, Usage: 9 * gb})
	sp, _ = Measure(context.Background(), srcSvc, dstSvc)
	if sp.Fits(true, true) || !sp.Fits(true, false) || !sp.Fits(false, true) || sp.SurelyTooBig(true) {
		t.Fatalf("6 GB free: both should not fit, each alone should: %+v", sp)
	}
	// Pooled Workspace storage: usage is the organisation's, so a huge
	// Gmail estimate must not refuse a sync; Drive is the account's own.
	src.SetQuota(fakedrive.Quota{Usage: 100 * gb, UsageInDrive: 5 * gb})
	sp, _ = Measure(context.Background(), srcSvc, dstSvc)
	if sp.Fits(true, false) || sp.SurelyTooBig(false) || sp.SurelyTooBig(true) {
		t.Fatalf("pooled: %+v", sp)
	}
	src.SetQuota(fakedrive.Quota{Usage: 100 * gb, UsageInDrive: 7 * gb})
	if sp, _ = Measure(context.Background(), srcSvc, dstSvc); !sp.SurelyTooBig(true) {
		t.Fatalf("7 GB of Drive in 6 GB free must be refused: %+v", sp)
	}
	dst.SetQuota(fakedrive.Quota{Usage: 9 * gb})
	sp, _ = Measure(context.Background(), srcSvc, dstSvc)
	if !sp.NewUnlimited || !sp.Fits(true, true) {
		t.Fatalf("unlimited: %+v", sp)
	}
}

func TestBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 999: "999 B", 1500: "1.5 kB", 12_300_000_000: "12.3 GB"} {
		if got := Bytes(n); got != want {
			t.Errorf("Bytes(%d) = %q, want %q", n, got, want)
		}
	}
}
