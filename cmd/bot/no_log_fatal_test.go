package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// This file is the source-level smoke test of requirement 13.10 (design
// "Testing Strategy": «`cmd/bot` 与 `internal/*` 中不出现 `log.Fatal`»). It is the
// compensating control for an invariant no type system can express: the process
// must only ever leave through main, so that EVERY failure path — startup
// rollback included — runs the four-layer graceful ordering
// (StopReceivingAll → WaitEventsZeroAll → Close → StopBroadcasts → db.Close)
// before the process dies.
//
// Two rules are asserted, and they are deliberately asymmetric:
//
//   - log.Fatal / log.Fatalf / log.Fatalln are forbidden EVERYWHERE, main
//     included. They call os.Exit(1) internally, which skips every deferred call
//     and every rollback step, and they do it from wherever the failure was
//     noticed rather than from the one place that knows how to shut down.
//   - os.Exit is forbidden everywhere EXCEPT inside func main. That single call
//     is how the non-zero exit code of requirements 13.10 / 13.11 reaches the
//     shell: run() returns an error, main logs it and translates it into the exit
//     status, and by then all deferred cleanup has already run.
//
// Why it parses instead of grepping:
//
// The production doc comments talk ABOUT log.Fatal in prose — main.go's package
// comment says startup failures «never call log.Fatal», gracefulShutdown's
// comment repeats it, and main_test.go names it three more times. A substring or
// regex scan flags every one of those and would have to be neutered with
// exceptions until it no longer polices anything. So the scan runs over the AST:
// only a *ast.CallExpr whose callee resolves, through the file's own import
// table, to the standard log or os package can ever be reported. Comments and
// string literals are not call expressions, so they cannot produce a finding —
// TestNoLogFatalAnalyzerSelfCheck pins that with the real doc-comment wording.
//
// Resolving through the import table (rather than matching the literal text
// "log.") also means an alias cannot hide a violation (`stdlog "log"` is caught)
// while unrelated Fatals stay clean (`t.Fatalf` is a method on *testing.T, and a
// third-party package that happens to be named log is a different import path).
// A dot-import of log or os would defeat the selector analysis entirely, so it is
// reported as a violation in its own right rather than silently skipped.
//
// Known, accepted limits: a local variable shadowing the identifier `log` or `os`
// would be read as the package (conservative — it can only over-report, and no
// such shadow exists), and a Fatalf METHOD call on a *log.Logger value cannot be
// distinguished from any other Fatalf without type checking. Neither shape occurs
// in this repository; the scan-coverage test is what keeps the check from quietly
// degrading into a no-op if that ever changes.
//
// Every package-level identifier added by this file is prefixed with nlf, so it
// cannot collide with main_test.go or smoke_config_test.go.

// nlfModulePath is the module line this test expects to find in the go.mod that
// marks the repository root, so a stray go.mod in a parent directory cannot
// silently redirect the scan somewhere else.
const nlfModulePath = "module lark-forsaken-mail"

// nlfFatalFuncs are the standard log functions that exit the process. log.Panic*
// is deliberately absent: it unwinds through deferred calls, so it does not break
// the shutdown ordering this test protects.
var nlfFatalFuncs = map[string]bool{
	"Fatal":   true,
	"Fatalf":  true,
	"Fatalln": true,
}

// nlfMinScannedFiles is a floor on the number of production files scanned. The
// failure mode of a source-level assertion is not a false alarm but silence: if
// the walk stops finding files, the checks below pass vacuously. internal/**
// alone currently holds well over fifty non-test files.
const nlfMinScannedFiles = 40

// nlfAnchorFiles must be part of every scan. They are the files that actually own
// startup, shutdown, the Bot layer, the database and core IO, i.e. the places
// where a "just bail out here" shortcut would be most tempting.
var nlfAnchorFiles = []string{
	"cmd/bot/main.go",
	"internal/config/config.go",
	"internal/db/migrate.go",
	"internal/io/io.go",
	"internal/lark/manager.go",
}

// nlfSkipDirs are directory names the Go toolchain itself ignores or that hold
// fixtures rather than production code. Directories starting with "." or "_" are
// skipped as well.
var nlfSkipDirs = map[string]bool{
	"vendor":       true,
	"testdata":     true,
	"node_modules": true,
}

// nlfFile is one scanned source file: the absolute path used to read it, plus the
// repository-relative slash path used in failure messages.
type nlfFile struct {
	abs string
	rel string
}

// nlfFinding is one classified log/os call: where it is, what it is, and why it
// matters.
type nlfFinding struct {
	file string
	line int
	call string
	why  string
}

func (f nlfFinding) String() string { return f.file + ":" + strconv.Itoa(f.line) }

// nlfResult is what the analyzer reports about a single file.
type nlfResult struct {
	// violations are the calls requirement 13.10 forbids.
	violations []nlfFinding
	// exitsInMain are the os.Exit calls that are permitted, because they sit in
	// func main. Keeping them (instead of dropping them) is what lets the
	// coverage test prove the allow-branch fires on real code.
	exitsInMain []nlfFinding
	// classified counts every log.Fatal*/os.Exit call the analyzer recognized,
	// permitted or not.
	classified int
}

// ---------------------------------------------------------------------------
// Requirement 13.10 — the process only exits through main
// ---------------------------------------------------------------------------

// TestNoLogFatalOutsideMain asserts that no production file under cmd/bot or
// internal/** calls log.Fatal/Fatalf/Fatalln, and that os.Exit appears nowhere
// but inside func main (requirement 13.10).
func TestNoLogFatalOutsideMain(t *testing.T) {
	fset := token.NewFileSet()
	for _, file := range nlfSourceFiles(t) {
		res := nlfCheck(fset, file.rel, nlfParse(t, fset, file))
		for _, v := range res.violations {
			t.Errorf("%s: %s is forbidden (requirement 13.10): %s", v, v.call, v.why)
		}
	}
}

// TestNoLogFatalScanCoverage guards the scanner. It asserts the walk really
// reaches the production tree (file count floor plus the five anchor files) and
// that the one permitted route out of the process — os.Exit inside func main — is
// actually found, which is the only evidence that the allow-branch of the
// analyzer runs against real source rather than only against fixtures.
func TestNoLogFatalScanCoverage(t *testing.T) {
	files := nlfSourceFiles(t)
	if len(files) < nlfMinScannedFiles {
		t.Errorf("scanned %d production file(s), want at least %d: the walk is no longer reaching cmd/bot and internal/**",
			len(files), nlfMinScannedFiles)
	}

	scanned := make(map[string]bool, len(files))
	for _, f := range files {
		scanned[f.rel] = true
		if strings.HasSuffix(f.rel, "_test.go") {
			t.Errorf("test file %s entered the scan; only production files are in scope", f.rel)
		}
	}
	for _, anchor := range nlfAnchorFiles {
		if !scanned[anchor] {
			t.Errorf("%s was not scanned: the file set no longer covers the code that owns startup and shutdown", anchor)
		}
	}

	fset := token.NewFileSet()
	var exits []nlfFinding
	classified := 0
	for _, file := range files {
		res := nlfCheck(fset, file.rel, nlfParse(t, fset, file))
		exits = append(exits, res.exitsInMain...)
		classified += res.classified
	}
	if len(exits) == 0 {
		t.Errorf("no os.Exit call was found inside func main across %d scanned file(s); main must translate run()'s error into the non-zero exit code (requirements 13.10, 13.11), so either that call is gone or the analyzer stopped recognizing it",
			len(files))
	}
	for _, e := range exits {
		if e.file != "cmd/bot/main.go" {
			t.Errorf("%s: os.Exit inside func main found outside cmd/bot/main.go; this repository has exactly one entry point", e)
		}
	}
	if classified == 0 {
		t.Error("the analyzer classified no log.Fatal*/os.Exit call at all: import resolution is broken, so both assertions would pass for the wrong reason")
	}
}

// TestNoLogFatalAnalyzerSelfCheck exercises the analyzer against synthetic
// sources. A clean repository never lets the checks above demonstrate that they
// CAN fail, so the violations requirement 13.10 forbids are constructed here and
// the analyzer is required to flag them — and the shapes that must stay silent
// (the production doc-comment wording, t.Fatalf, a same-named third-party
// package) are required not to be flagged.
func TestNoLogFatalAnalyzerSelfCheck(t *testing.T) {
	// nlfSelfCase.src is parsed as a whole file; want lists the expected
	// violations as "line:call", wantExits the permitted os.Exit calls likewise.
	type nlfSelfCase struct {
		name      string
		src       string
		want      []string
		wantExits []string
	}

	cases := []nlfSelfCase{
		{
			// The false-positive guard, quoting the real wording of main.go's
			// package comment and gracefulShutdown's comment. A text scan reports
			// four hits here; the analyzer must report none.
			name: "prose and string literals are not calls",
			src: `package main

// Every startup failure rolls back through the SAME graceful ordering and
// returns a non-zero exit code; it never calls log.Fatal (requirements 2.12,
// 2.14, 13.1, 13.11). None of those paths calls log.Fatal (requirement 13.10).
import "log"

// run explains that os.Exit skips deferred calls.
func run() error {
	log.Printf("fatal: %v", "log.Fatalf is only mentioned here")
	const doc = "never log.Fatalln; call os.Exit only from main"
	return nil
}
`,
		},
		{
			name: "log.Fatal family is forbidden even in main",
			src: `package main

import "log"

func main() {
	log.Fatal("no")
	log.Fatalf("no %v", 1)
	log.Fatalln("no")
}
`,
			want: []string{"6:log.Fatal", "7:log.Fatalf", "8:log.Fatalln"},
		},
		{
			name: "an alias cannot hide a Fatal",
			src: `package main

import stdlog "log"

func run() error {
	stdlog.Fatalf("no %v", 1)
	return nil
}
`,
			want: []string{"6:stdlog.Fatalf"},
		},
		{
			name: "os.Exit is permitted in main and forbidden elsewhere",
			src: `package main

import (
	"log"
	"os"
)

var nlfBoom = func() int { os.Exit(3); return 0 }()

func main() {
	if err := run(); err != nil {
		log.Printf("fatal: %v", err)
		os.Exit(1)
	}
}

func run() error {
	os.Exit(2)
	return nil
}

func helper() {
	defer os.Exit(4)
}
`,
			want:      []string{"8:os.Exit", "18:os.Exit", "23:os.Exit"},
			wantExits: []string{"13:os.Exit"},
		},
		{
			// main is only special in package main, and only as the plain
			// function: a method named main, or a main in a library package,
			// gets no exemption.
			name: "only func main of package main is exempt",
			src: `package lark

import "os"

func main() {
	os.Exit(1)
}
`,
			want: []string{"6:os.Exit"},
		},
		{
			name: "method main gets no exemption",
			src: `package main

import "os"

type nlfT struct{}

func (nlfT) main() {
	os.Exit(1)
}
`,
			want: []string{"8:os.Exit"},
		},
		{
			// Unrelated Fatals must stay clean: t.Fatalf is a method on a value,
			// and a third-party package whose name is log is a different import
			// path than the standard library's.
			name: "unrelated Fatal calls are not reported",
			src: `package main

import (
	log "example.com/thirdparty/log"
	"log/slog"
	"testing"
)

func helper(t *testing.T) {
	t.Fatalf("this is the test framework, not the process")
	log.Fatalf("a different package that merely shares the name")
	slog.Info("structured logging is unaffected")
}
`,
		},
		{
			name: "dot-importing log or os is itself a violation",
			src: `package main

import (
	. "log"
	. "os"
)

func run() error {
	Fatalf("invisible to a selector scan")
	Exit(1)
	return nil
}
`,
			want: []string{`1:. "log"`, `1:. "os"`},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "synthetic.go", c.src, parser.ParseComments)
			if err != nil {
				t.Fatalf("parse synthetic source: %v", err)
			}
			res := nlfCheck(fset, "synthetic.go", f)

			if got := nlfRender(res.violations); !nlfEqual(got, c.want) {
				t.Errorf("violations = %v, want %v", got, c.want)
			}
			if got := nlfRender(res.exitsInMain); !nlfEqual(got, c.wantExits) {
				t.Errorf("os.Exit calls in main = %v, want %v", got, c.wantExits)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The analyzer
// ---------------------------------------------------------------------------

// nlfCheck classifies every log.Fatal*/os.Exit call in one parsed file.
//
// A call is only classified when its callee is a selector on an identifier that
// the file's own import table maps to the standard "log" or "os" package, which
// is what keeps comments, string literals, t.Fatalf and same-named third-party
// packages out of the result. os.Exit inside func main of package main is
// recorded as permitted; everything else is a violation.
func nlfCheck(fset *token.FileSet, rel string, f *ast.File) nlfResult {
	var res nlfResult
	named, dotted := nlfImports(f)

	// A dot-import of log or os makes Fatalf/Exit callable with no qualifier at
	// all, which no selector analysis can see. Report it instead of going blind.
	for _, path := range dotted {
		if path != "log" && path != "os" {
			continue
		}
		res.violations = append(res.violations, nlfFinding{
			file: rel,
			line: fset.Position(f.Pos()).Line,
			call: ". " + strconv.Quote(path),
			why: "dot-importing " + strconv.Quote(path) +
				" makes unqualified Fatal/Exit calls invisible to this check; import it under its own name",
		})
	}

	for _, decl := range f.Decls {
		fn, isFunc := decl.(*ast.FuncDecl)
		inMain := isFunc && fn.Recv == nil && fn.Name.Name == "main" && f.Name.Name == "main"

		ast.Inspect(decl, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			path, imported := named[pkg.Name]
			if !imported {
				return true
			}

			name := sel.Sel.Name
			finding := nlfFinding{
				file: rel,
				line: fset.Position(call.Pos()).Line,
				call: pkg.Name + "." + name,
			}
			switch {
			case path == "log" && nlfFatalFuncs[name]:
				res.classified++
				finding.why = "it calls os.Exit internally, so deferred cleanup and the graceful shutdown ordering (stop receiving → drain events → stop broadcasts → close the database) are skipped; return an error instead and let main set the exit code"
				res.violations = append(res.violations, finding)
			case path == "os" && name == "Exit":
				res.classified++
				if inMain {
					res.exitsInMain = append(res.exitsInMain, finding)
					break
				}
				finding.why = "only func main may exit the process; everywhere else, return an error up to main so the rollback runs first"
				res.violations = append(res.violations, finding)
			}
			return true
		})
	}
	return res
}

// nlfImports splits a file's imports into the named ones (local name → import
// path, covering both plain and aliased imports) and the paths of any
// dot-imports. Blank imports are dropped: they bind no identifier, so they cannot
// carry a call.
func nlfImports(f *ast.File) (named map[string]string, dotted []string) {
	named = make(map[string]string, len(f.Imports))
	for _, spec := range f.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		switch {
		case spec.Name == nil:
			// No alias: the local name is the last path element, which is right
			// for every import in this repository and for "log" and "os" in
			// particular.
			named[path[strings.LastIndex(path, "/")+1:]] = path
		case spec.Name.Name == ".":
			dotted = append(dotted, path)
		case spec.Name.Name == "_":
			// Bound to nothing; unreachable as a call qualifier.
		default:
			named[spec.Name.Name] = path
		}
	}
	return named, dotted
}

// ---------------------------------------------------------------------------
// File discovery
// ---------------------------------------------------------------------------

// nlfSourceFiles returns the production files in scope: cmd/bot/*.go plus every
// internal/**/*.go, test files excluded. The list is sorted so failures come out
// in a stable order.
func nlfSourceFiles(t *testing.T) []nlfFile {
	t.Helper()
	root := nlfRepoRoot(t)

	var files []nlfFile
	add := func(abs string) {
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			t.Fatalf("relativize %s against %s: %v", abs, root, err)
		}
		files = append(files, nlfFile{abs: abs, rel: filepath.ToSlash(rel)})
	}

	// cmd/bot/*.go — the task names this directory, not all of cmd/**, because
	// it is the only command in the module.
	botDir := filepath.Join(root, "cmd", "bot")
	entries, err := os.ReadDir(botDir)
	if err != nil {
		t.Fatalf("read %s: %v", botDir, err)
	}
	for _, e := range entries {
		if !e.IsDir() && nlfIsProductionGo(e.Name()) {
			add(filepath.Join(botDir, e.Name()))
		}
	}

	// internal/**/*.go.
	internalDir := filepath.Join(root, "internal")
	walkErr := filepath.WalkDir(internalDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != internalDir && nlfSkipDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if nlfIsProductionGo(d.Name()) {
			add(path)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk %s: %v", internalDir, walkErr)
	}

	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	return files
}

// nlfRepoRoot finds the repository root by walking up from the working directory
// (which is cmd/bot when this test runs) until it meets the module's go.mod. The
// module line is verified so the scan cannot be redirected by an unrelated go.mod
// in some parent directory.
func nlfRepoRoot(t *testing.T) string {
	t.Helper()
	start, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("resolve working directory: %v", err)
	}
	for dir := start; ; {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			if !strings.Contains(string(data), nlfModulePath) {
				t.Fatalf("go.mod at %s does not declare %q: cannot identify the repository root", dir, nlfModulePath)
			}
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no %q go.mod found in any parent of %s: cannot locate the repository root", nlfModulePath, start)
		}
		dir = parent
	}
}

// nlfIsProductionGo reports whether a file name is a non-test Go source file.
func nlfIsProductionGo(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

// nlfSkipDir reports whether a directory is out of scope: vendored or fixture
// trees, plus the "." / "_" prefixes the Go toolchain itself ignores.
func nlfSkipDir(name string) bool {
	return nlfSkipDirs[name] || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

// nlfParse parses one file. Comments are kept deliberately: they are the shape a
// naive scan trips over, so the analyzer is exercised WITH them present.
func nlfParse(t *testing.T, fset *token.FileSet, file nlfFile) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(fset, file.abs, nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse %s: %v", file.rel, err)
	}
	return f
}

// ---------------------------------------------------------------------------
// Self-check helpers
// ---------------------------------------------------------------------------

// nlfRender renders findings as "line:call" for comparison in the self-check.
func nlfRender(findings []nlfFinding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, strconv.Itoa(f.line)+":"+f.call)
	}
	sort.Strings(out)
	return out
}

// nlfEqual compares two rendered finding lists, treating nil and empty alike.
func nlfEqual(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	sorted := append([]string(nil), want...)
	sort.Strings(sorted)
	for i := range got {
		if got[i] != sorted[i] {
			return false
		}
	}
	return true
}
