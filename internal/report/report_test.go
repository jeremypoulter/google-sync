package report

import (
	"encoding/csv"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jeremypoulter/google-sync/internal/state"
)

func TestSaveWritesReadableCSV(t *testing.T) {
	run := &state.Run{ID: 7, Service: state.Drive, Started: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)}
	events := []state.Event{
		{At: run.Started, Kind: state.EventCopied, SrcID: "s1", Name: "Plan, final"},
		{At: run.Started, Kind: state.EventConflict, SrcID: "s2", Name: "=HYPERLINK(\"x\")", Detail: "both edited"},
	}
	path, err := Save(t.TempDir(), run, events)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(path, "drive-") || !strings.HasSuffix(path, "-run7.csv") {
		t.Errorf("path %s", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(b), "\uFEFF"))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[1][3] != "Plan, final" || rows[1][2] != "copied" {
		t.Fatalf("rows %q", rows)
	}
	if rows[2][3] != `'=HYPERLINK("x")` || !strings.HasPrefix(rows[2][2], "CONFLICT") {
		t.Fatalf("formula not neutralised: %q", rows[2])
	}
}
