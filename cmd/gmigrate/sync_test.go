package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jeremypoulter/google-sync/internal/preflight"
)

const gb = 1_000_000_000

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
