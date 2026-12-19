// Package report writes a sync run's report as a CSV file that opens in
// Excel or Google Sheets: one line per copied, updated, skipped, failed or
// conflicting item, plus items deleted at the source.
package report

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jeremypoulter/google-sync/internal/state"
)

// Header is the CSV's first line.
var Header = []string{"time", "service", "what", "name", "source id", "detail"}

// kindText says what an event kind means in plain words.
var kindText = map[string]string{
	state.EventCopied:   "copied",
	state.EventUpdated:  "updated",
	state.EventSkipped:  "not copied",
	state.EventFailed:   "FAILED",
	state.EventConflict: "CONFLICT: edited in both accounts",
	state.EventDeleted:  "deleted in old account (kept)",
	state.EventWarning:  "warning",
}

// WriteCSV writes a run's events.
func WriteCSV(w io.Writer, run *state.Run, events []state.Event) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(Header); err != nil {
		return err
	}
	for _, e := range events {
		what := kindText[e.Kind]
		if what == "" {
			what = e.Kind
		}
		if err := cw.Write([]string{
			e.At.Local().Format("2006-01-02 15:04:05"), run.Service, what,
			safe(e.Name), safe(e.SrcID), safe(e.Detail),
		}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// safe stops a spreadsheet from treating a value (a file name, say) as a
// formula.
func safe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// Save writes a run's report into dir/reports and returns the file's path.
func Save(dir string, run *state.Run, events []state.Event) (string, error) {
	return SaveAs(dir, run, events, "")
}

// SaveAs is Save with a suffix added to the file name. The file is written
// in full beside the target and then moved over it, so a failed write
// leaves any earlier report as it was.
func SaveAs(dir string, run *state.Run, events []state.Event, suffix string) (string, error) {
	rdir := filepath.Join(dir, "reports")
	if err := os.MkdirAll(rdir, 0o700); err != nil {
		return "", err
	}
	started := run.Started
	if started.IsZero() {
		started = time.Now()
	}
	path := filepath.Join(rdir, fmt.Sprintf("%s-%s-run%d%s.csv", run.Service, started.Local().Format("2006-01-02-150405"), run.ID, suffix))
	f, err := os.CreateTemp(rdir, ".report-*.tmp")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	// A byte order mark makes Excel read the file as UTF-8.
	if _, err := f.WriteString("\uFEFF"); err != nil {
		return fail(err)
	}
	if err := WriteCSV(f, run, events); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return path, nil
}
