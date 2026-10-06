package testutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// srcscan.go is the shared scan root of the module's source-level guard tests
// (multi-app-support-remediation 2.29 / 2.42 / 2.46): internal/db's
// sql_source_test.go is the first user, internal/config's App_ID source guard
// reuses it. It answers one question — "which files make up this module's
// non-test source?" — so the guards do not each grow their own notion of it.
//
// The answer is the whole module, not the calling package. A guard that only
// reads its own package directory silently exempts every other package, which
// is the defect requirement 2.29 fixes (the pre-migration fixture writer in
// this very package was outside the SQL guard's reach).
//
// The only directory skipped is `.git` (version-control metadata, never
// source). No package directory is excluded: excluding one would be exactly the
// by-directory whitelist requirement 3.28 forbids. A guard that has a real
// reason to treat a file differently must say so per file, in the guard, where
// the reason can be checked.
//
// Paths are returned slash-separated and relative to the module root, so a
// failure message names "internal/db/domain.go" on every OS and a table keyed
// by path means the same thing on Windows and Linux.
//
// No production code imports this package, and nothing here issues SQL.

// FindModuleRoot returns the nearest directory at or above dir that holds a
// go.mod file. dir is made absolute first.
func FindModuleRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("testutil: resolve %q: %w", dir, err)
	}
	for cur := abs; ; {
		info, err := os.Stat(filepath.Join(cur, "go.mod"))
		switch {
		case err == nil && !info.IsDir():
			return cur, nil
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return "", fmt.Errorf("testutil: stat go.mod in %q: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("testutil: no go.mod at or above %q", abs)
		}
		cur = parent
	}
}

// ListModuleSourceFiles returns every non-test .go file under root, as sorted,
// slash-separated paths relative to root. "Non-test" means the name does not
// end in _test.go; build constraints are not evaluated, so a file excluded from
// some builds is still listed (the conservative reading for a guard).
func ListModuleSourceFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("testutil: walk %q: %w", root, err)
	}
	sort.Strings(files)
	return files, nil
}

// ModuleSourceFiles resolves the module root from the working directory (a test
// runs with its package directory as the working directory) and lists the
// module's non-test .go files, as ListModuleSourceFiles does. It fails the test
// if the root cannot be found or holds no source at all, so a guard built on it
// cannot pass by scanning nothing.
//
// Read a listed file with filepath.Join(root, filepath.FromSlash(file)).
func ModuleSourceFiles(t testing.TB) (root string, files []string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("testutil: working directory: %v", err)
	}
	root, err = FindModuleRoot(wd)
	if err != nil {
		t.Fatalf("%v", err)
	}
	files, err = ListModuleSourceFiles(root)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if len(files) == 0 {
		t.Fatalf("testutil: no non-test .go files under module root %q", root)
	}
	return root, files
}
