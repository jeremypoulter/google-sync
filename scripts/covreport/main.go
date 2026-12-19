// Command covreport turns Go coverage profiles into a Markdown report for CI.
//
// It merges the profiles given as label=path arguments (one per OS), counting
// a block as covered when any run covered it, and prints total and
// per-package statement coverage. With -base it adds the change against an
// earlier merged profile, such as the one saved by the last run on main.
//
//	go run ./scripts/covreport -base main.cover -merged merged.cover \
//	    ubuntu=ubuntu.cover windows=windows.cover > report.md
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Marker is the first line of the report, so CI can find and update its own
// PR comment.
const Marker = "<!-- gmigrate-coverage-report -->"

// block is one statement block of a profile: its statement count and whether
// any run executed it.
type block struct {
	stmts   int
	covered bool
}

// profile maps "file:start,end" to its block.
type profile map[string]block

// parseProfile reads a `go test -coverprofile` file.
func parseProfile(r io.Reader) (profile, error) {
	p := profile{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		// file:start.col,end.col numStmts count
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("line %d: want 3 fields, got %q", n, line)
		}
		stmts, err := strconv.Atoi(f[1])
		if err != nil {
			return nil, fmt.Errorf("line %d: statements: %w", n, err)
		}
		count, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("line %d: count: %w", n, err)
		}
		b := p[f[0]]
		b.stmts = stmts
		b.covered = b.covered || count > 0
		p[f[0]] = b
	}
	return p, sc.Err()
}

func readProfile(name string) (profile, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	p, err := parseProfile(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return p, nil
}

// merge folds o into p: a block is covered if either covered it.
func (p profile) merge(o profile) {
	for k, b := range o {
		m := p[k]
		m.stmts = b.stmts
		m.covered = m.covered || b.covered
		p[k] = m
	}
}

// write saves p as a "set" mode profile, sorted so the output is stable.
func (p profile) write(w io.Writer) error {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	bw := bufio.NewWriter(w)
	fmt.Fprintln(bw, "mode: set")
	for _, k := range keys {
		c := 0
		if p[k].covered {
			c = 1
		}
		fmt.Fprintf(bw, "%s %d %d\n", k, p[k].stmts, c)
	}
	return bw.Flush()
}

// counts is covered and total statements.
type counts struct{ covered, total int }

func (c counts) pct() float64 {
	if c.total == 0 {
		return 0
	}
	return 100 * float64(c.covered) / float64(c.total)
}

func (c *counts) add(b block) {
	c.total += b.stmts
	if b.covered {
		c.covered += b.stmts
	}
}

// without returns p less the blocks whose file matches re.
func (p profile) without(re *regexp.Regexp) profile {
	if re == nil {
		return p
	}
	out := profile{}
	for k, b := range p {
		if file, _, _ := strings.Cut(k, ":"); !re.MatchString(file) {
			out[k] = b
		}
	}
	return out
}

// byPackage sums p per package (the directory of each file) and in total.
func (p profile) byPackage() (map[string]counts, counts) {
	pkgs := map[string]counts{}
	var all counts
	for k, b := range p {
		file, _, _ := strings.Cut(k, ":")
		pkg := path.Dir(file)
		c := pkgs[pkg]
		c.add(b)
		pkgs[pkg] = c
		all.add(b)
	}
	return pkgs, all
}

// run is one labelled input profile.
type run struct {
	label string
	prof  profile
}

// report writes the Markdown report. base may be nil.
func report(w io.Writer, runs []run, base profile, baseLabel, module string) {
	merged := profile{}
	for _, r := range runs {
		merged.merge(r.prof)
	}
	pkgs, total := merged.byPackage()

	var basePkgs map[string]counts
	var baseTotal counts
	if base != nil {
		basePkgs, baseTotal = base.byPackage()
	}

	fmt.Fprintln(w, Marker)
	fmt.Fprintln(w, "## Coverage")
	fmt.Fprintln(w)
	line := fmt.Sprintf("**Total: %.1f%%** of statements (%d of %d)", total.pct(), total.covered, total.total)
	if base != nil {
		line += fmt.Sprintf(", %s vs %s", delta(total.pct()-baseTotal.pct()), baseLabel)
	}
	fmt.Fprintln(w, line)
	fmt.Fprintln(w)
	if len(runs) > 1 {
		parts := make([]string, 0, len(runs))
		for _, r := range runs {
			_, t := r.prof.byPackage()
			parts = append(parts, fmt.Sprintf("%s %.1f%%", r.label, t.pct()))
		}
		fmt.Fprintf(w, "Per OS: %s. The total counts a statement as covered if any OS ran it.\n\n", strings.Join(parts, " · "))
	}
	if base == nil {
		fmt.Fprintln(w, "_No coverage from main was found to compare with._")
		fmt.Fprintln(w)
	}

	names := make([]string, 0, len(pkgs))
	for n := range pkgs {
		names = append(names, n)
	}
	for n := range basePkgs {
		if _, ok := pkgs[n]; !ok {
			names = append(names, n)
		}
	}
	sort.Strings(names)

	if base != nil {
		fmt.Fprintln(w, "| Package | Statements | Coverage | Change |")
		fmt.Fprintln(w, "| --- | ---: | ---: | ---: |")
	} else {
		fmt.Fprintln(w, "| Package | Statements | Coverage |")
		fmt.Fprintln(w, "| --- | ---: | ---: |")
	}
	for _, n := range names {
		short := strings.TrimPrefix(strings.TrimPrefix(n, module), "/")
		if short == "" {
			short = n
		}
		c, ok := pkgs[n]
		if base == nil {
			fmt.Fprintf(w, "| `%s` | %d | %.1f%% |\n", short, c.total, c.pct())
			continue
		}
		b, hadBase := basePkgs[n]
		switch {
		case !ok:
			fmt.Fprintf(w, "| `%s` | removed | | |\n", short)
		case !hadBase:
			fmt.Fprintf(w, "| `%s` | %d | %.1f%% | new |\n", short, c.total, c.pct())
		default:
			fmt.Fprintf(w, "| `%s` | %d | %.1f%% | %s |\n", short, c.total, c.pct(), delta(c.pct()-b.pct()))
		}
	}
}

// delta formats a change in percentage points.
func delta(d float64) string {
	switch {
	case d >= 0.05:
		return fmt.Sprintf("🟢 +%.1f pts", d)
	case d <= -0.05:
		return fmt.Sprintf("🔴 %.1f pts", d)
	default:
		return "no change"
	}
}

func main() {
	if err := mainErr(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "covreport:", err)
		os.Exit(1)
	}
}

func mainErr(args []string, stdout io.Writer) error {
	fl := flag.NewFlagSet("covreport", flag.ContinueOnError)
	baseFile := fl.String("base", "", "merged profile to compare with; ignored if missing")
	baseLabel := fl.String("base-label", "main", "name of the -base profile in the report")
	mergedOut := fl.String("merged", "", "also write the merged profile here")
	module := fl.String("module", "github.com/jeremypoulter/google-sync", "module path to trim from package names")
	exclude := fl.String("exclude", `/internal/fake[^/]*/|/scripts/`,
		"leave out files whose path matches this regexp (test doubles and CI tools); empty for none")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() == 0 {
		return errors.New("usage: covreport [flags] label=profile [label=profile ...]")
	}

	var skip *regexp.Regexp
	if *exclude != "" {
		re, err := regexp.Compile(*exclude)
		if err != nil {
			return fmt.Errorf("-exclude: %w", err)
		}
		skip = re
	}

	var runs []run
	for _, a := range fl.Args() {
		label, file, ok := strings.Cut(a, "=")
		if !ok {
			label, file = a, a
		}
		p, err := readProfile(file)
		if errors.Is(err, fs.ErrNotExist) {
			// A run that failed before writing coverage: report the rest.
			fmt.Fprintf(os.Stderr, "covreport: skipping %s: %v\n", label, err)
			continue
		}
		if err != nil {
			return err
		}
		runs = append(runs, run{label, p.without(skip)})
	}
	if len(runs) == 0 {
		return errors.New("no coverage profiles found")
	}

	var base profile
	if *baseFile != "" {
		p, err := readProfile(*baseFile)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		default:
			base = p.without(skip)
		}
	}

	if *mergedOut != "" {
		merged := profile{}
		for _, r := range runs {
			merged.merge(r.prof)
		}
		f, err := os.Create(*mergedOut)
		if err != nil {
			return err
		}
		if err := merged.write(f); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}

	report(stdout, runs, base, *baseLabel, *module)
	return nil
}
