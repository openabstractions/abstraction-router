package router

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/openabstractions/abstraction-identity/testisolation/personfolders"
)

// TestMain runs this package's tests with the person's per-user folders
// inside a temporary folder (personfolders.Main).
func TestMain(m *testing.M) {
	os.Exit(personfolders.Main(m))
}

var coreHostKinds struct {
	once sync.Once
	err  error
}

// useCoreHostKinds loads the catalogue the installer ships, once. The
// published repository lacks it, so a test that needs it skips there.
func useCoreHostKinds(t *testing.T) {
	t.Helper()
	path := privateInput(t, "../../../installer/engines/host-kinds.json")
	coreHostKinds.once.Do(func() { coreHostKinds.err = LoadHostKinds(path) })
	if coreHostKinds.err != nil {
		t.Fatal(coreHostKinds.err)
	}
}

func privateInput(t *testing.T, parts ...string) string {
	t.Helper()
	path := filepath.Join(parts...)
	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		dir, _ := filepath.Abs(".")
		for {
			if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
				if _, err := os.Stat(filepath.Join(dir, "scripts", "split.manifest")); err == nil {
					t.Fatalf("%s is missing from the private workspace; fix the path this test names", filepath.ToSlash(path))
				}
				break
			}
			if filepath.Dir(dir) == dir {
				break
			}
			dir = filepath.Dir(dir)
		}
		t.Skipf("%s is private-workspace input this repository does not publish; the private gate runs this check", filepath.ToSlash(path))
	}
	return path
}
