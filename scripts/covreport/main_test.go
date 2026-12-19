package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	linux = `mode: set
m/a/x.go:1.1,2.1 3 1
m/a/x.go:3.1,4.1 1 0
m/b/y.go:1.1,2.1 4 0
`
	windows = `mode: atomic
m/a/x.go:1.1,2.1 3 0
m/a/x.go:3.1,4.1 1 7
m/b/y.go:1.1,2.1 4 0
`
	mainProfile = `mode: set
m/a/x.go:1.1,2.1 3 1
m/a/x.go:3.1,4.1 1 0
m/b/y.go:1.1,2.1 4 0
m/c/z.go:1.1,2.1 2 0
`
)

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMergesRunsAndComparesWithBase(t *testing.T) {
	dir := t.TempDir()
	l := write(t, dir, "l.cover", linux)
	w := write(t, dir, "w.cover", windows)
	b := write(t, dir, "main.cover", mainProfile)
	merged := filepath.Join(dir, "merged.cover")

	var out bytes.Buffer
	err := mainErr([]string{"-module", "m", "-base", b, "-merged", merged, "linux=" + l, "windows=" + w}, &out)
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		Marker,
		// a is fully covered once both OSes are counted: 4 of 8 overall.
		"**Total: 50.0%** of statements (4 of 8), 🟢 +20.0 pts vs main",
		"Per OS: linux 37.5% · windows 12.5%.",
		"| `a` | 4 | 100.0% | 🟢 +25.0 pts |",
		"| `b` | 4 | 0.0% | no change |",
		"| `c` | removed | | |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}

	m, err := os.ReadFile(merged)
	if err != nil {
		t.Fatal(err)
	}
	wantMerged := "mode: set\nm/a/x.go:1.1,2.1 3 1\nm/a/x.go:3.1,4.1 1 1\nm/b/y.go:1.1,2.1 4 0\n"
	if string(m) != wantMerged {
		t.Errorf("merged profile:\n%s\nwant:\n%s", m, wantMerged)
	}
}

func TestMissingBaseAndRunAreSkipped(t *testing.T) {
	dir := t.TempDir()
	l := write(t, dir, "l.cover", linux)

	var out bytes.Buffer
	err := mainErr([]string{"-module", "m", "-base", filepath.Join(dir, "none"), "linux=" + l, "windows=" + filepath.Join(dir, "gone")}, &out)
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"**Total: 37.5%** of statements (3 of 8)\n",
		"No coverage from main was found",
		"| `a` | 4 | 75.0% |\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Per OS") {
		t.Errorf("one run should not list per-OS totals:\n%s", got)
	}
}

func TestNewPackageAndErrors(t *testing.T) {
	dir := t.TempDir()
	b := write(t, dir, "main.cover", "mode: set\nm/b/y.go:1.1,2.1 4 0\n")
	l := write(t, dir, "l.cover", linux)

	var out bytes.Buffer
	if err := mainErr([]string{"-module", "m", "-base", b, l}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "| `a` | 4 | 75.0% | new |") {
		t.Errorf("new package not marked:\n%s", out.String())
	}

	if err := mainErr(nil, &out); err == nil {
		t.Error("no profiles: want an error")
	}
	if err := mainErr([]string{filepath.Join(dir, "gone")}, &out); err == nil {
		t.Error("only missing profiles: want an error")
	}
	bad := write(t, dir, "bad.cover", "mode: set\nm/a/x.go:1.1,2.1 three 1\n")
	if err := mainErr([]string{bad}, &out); err == nil {
		t.Error("bad profile: want an error")
	}
}

func TestExclude(t *testing.T) {
	dir := t.TempDir()
	l := write(t, dir, "l.cover", "mode: set\nm/internal/fakex/f.go:1.1,2.1 5 0\nm/scripts/t/t.go:1.1,2.1 5 0\nm/a/x.go:1.1,2.1 1 1\n")

	var out bytes.Buffer
	if err := mainErr([]string{"-module", "m", l}, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "**Total: 100.0%** of statements (1 of 1)") || strings.Contains(got, "fakex") {
		t.Errorf("test doubles and scripts not left out:\n%s", got)
	}
	out.Reset()
	if err := mainErr([]string{"-module", "m", "-exclude", "", l}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "(1 of 11)") {
		t.Errorf("-exclude '' should keep everything:\n%s", out.String())
	}
	if err := mainErr([]string{"-exclude", "(", l}, &out); err == nil {
		t.Error("bad -exclude: want an error")
	}
}
