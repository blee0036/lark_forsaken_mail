package testutil

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestModuleSourceFiles pins the shared scan root of the source-level guards:
// the module root is found by walking up to go.mod, and the listing is every
// non-test .go file of the whole module — not of the calling package — with
// only .git skipped.
func TestModuleSourceFiles(t *testing.T) {
	t.Run("synthetic tree", func(t *testing.T) {
		root := t.TempDir()
		for _, f := range []string{
			"go.mod",
			"a.go",
			"a_test.go",
			"notes.txt",
			".git/hooks/x.go",
			"internal/testutil/fixture.go",
			"internal/testutil/fixture_test.go",
			"cmd/bot/main.go",
		} {
			p := filepath.Join(root, filepath.FromSlash(f))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("package x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Walking up from a nested directory lands on the go.mod directory.
		got, err := FindModuleRoot(filepath.Join(root, "internal", "testutil"))
		if err != nil {
			t.Fatalf("FindModuleRoot: %v", err)
		}
		if want, _ := filepath.Abs(root); got != want {
			t.Errorf("FindModuleRoot = %q, want %q", got, want)
		}

		files, err := ListModuleSourceFiles(root)
		if err != nil {
			t.Fatalf("ListModuleSourceFiles: %v", err)
		}
		want := []string{"a.go", "cmd/bot/main.go", "internal/testutil/fixture.go"}
		if !slices.Equal(files, want) {
			t.Errorf("ListModuleSourceFiles = %v, want %v (test files, non-Go files and .git excluded; testutil NOT excluded)", files, want)
		}
	})

	t.Run("this module", func(t *testing.T) {
		root, files := ModuleSourceFiles(t)

		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(root, "internal", "testutil"); filepath.Clean(wd) != want {
			t.Errorf("module root %q is not two levels above this package (%q)", root, wd)
		}
		if !slices.IsSorted(files) {
			t.Errorf("listing is not sorted: %v", files)
		}
		for _, f := range files {
			if strings.Contains(f, `\`) || filepath.IsAbs(f) || !strings.HasSuffix(f, ".go") || strings.HasSuffix(f, "_test.go") {
				t.Errorf("listing entry %q is not a slash-separated, root-relative, non-test .go path", f)
			}
		}
		// Files of packages other than the caller prove the root is the module,
		// not the package directory.
		for _, f := range []string{"cmd/bot/main.go", "internal/db/db.go", "internal/testutil/srcscan.go"} {
			if !slices.Contains(files, f) {
				t.Errorf("listing does not contain %q", f)
			}
		}
		if slices.Contains(files, "internal/testutil/srcscan_test.go") {
			t.Error("listing contains this test file")
		}
	})
}
