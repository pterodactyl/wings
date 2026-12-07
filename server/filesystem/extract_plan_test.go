package filesystem

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveExtractDestination(t *testing.T) {
	cases := []struct {
		name        string
		dir         string
		destination string
		want        string
		wantErr     error
	}{
		{"empty destination is the current directory", "/world", "", "/world", nil},
		{"blank destination is the current directory", "/world", "   ", "/world", nil},
		{"current directory without a leading slash", "world", "", "/world", nil},
		{"relative destination", "/world", "backup", "/world/backup", nil},
		{"nested relative destination", "/", "a/b/c", "/a/b/c", nil},
		{"absolute destination", "/world", "/elsewhere/dir", "/elsewhere/dir", nil},
		{"absolute destination is the root", "/world", "/", "/", nil},
		{"dot segments are ignored", "/world", "./a/./b/", "/world/a/b", nil},
		{"parent of the current directory", "/a/b", "../c", "/a/c", nil},
		{"climbing back to the root", "/a", "..", "/", nil},
		{"relative destination escaping the root", "/a", "../../etc", "", ErrDestinationOutsideRoot},
		{"escaping from the root", "/", "..", "", ErrDestinationOutsideRoot},
		{"absolute destination escaping the root", "/a", "/../etc", "", ErrDestinationOutsideRoot},
		{"escaping after descending", "/", "a/../../b", "", ErrDestinationOutsideRoot},
		{"null byte", "/", "a\x00b", "", ErrInvalidDestination},
		{"destination too long", "/", strings.Repeat("a", maxArchiveEntryNameLength+1), "", ErrInvalidDestination},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := resolveExtractDestination(c.dir, c.destination)
			if c.wantErr != nil {
				require.True(t, errors.Is(err, c.wantErr), "got %v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
}

func TestEntryEscapesDestination(t *testing.T) {
	for name, want := range map[string]bool{
		"file.txt":                 false,
		"dir/file.txt":             false,
		"./dir/file.txt":           false,
		"/absolute/file.txt":       false,
		"dir/../file.txt":          false,
		"..":                       true,
		"../file.txt":              true,
		"../../etc/passwd":         true,
		"dir/../../file.txt":       true,
		"dir/sub/../../../file":    true,
		"dir/sub/../../file":       false,
		"..file":                   false,
		"dir/..hidden/../file.txt": false,
	} {
		assert.Equal(t, want, entryEscapesDestination(name), name)
	}
}

func TestRelativePath(t *testing.T) {
	assert.Equal(t, "a/b", relativePath("/", "/a/b"))
	assert.Equal(t, "a/b", relativePath("/dest", "/dest/a/b"))
	assert.Equal(t, "b", relativePath("/dest/a", "/dest/a/b"))
}

// fakeProbe is a pathProbe over a fixed set of paths.
type fakeProbe struct {
	states map[string]pathState
	errors map[string]error
	calls  map[string]int
}

func (f *fakeProbe) probe(p string) (pathState, error) {
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[p]++
	if err := f.errors[p]; err != nil {
		return pathOccupied, err
	}
	return f.states[p], nil
}

func scannerFor(dest string, states map[string]pathState) (*conflictScanner, *fakeProbe) {
	fp := &fakeProbe{states: states}
	return newConflictScanner(dest, fp.probe, maxReportedConflicts), fp
}

func TestConflictScannerNoConflicts(t *testing.T) {
	s, _ := scannerFor("/", map[string]pathState{
		"/unrelated.txt": pathOccupied,
		"/other":         pathDirectory,
	})
	s.AddDirectory("/world")
	s.AddFile("/world/level.dat")
	s.AddFile("/world/region/r.0.0.mca")
	s.AddSymlink("/world/link")

	assert.Equal(t, extractConflicts{}, s.Result())
}

func TestConflictScannerReportsExistingFiles(t *testing.T) {
	s, _ := scannerFor("/", map[string]pathState{
		"/world":                  pathDirectory,
		"/world/level.dat":        pathOccupied,
		"/world/region":           pathDirectory,
		"/world/region/r.0.0.mca": pathOccupied,
		"/world/playerdata":       pathDirectory,
	})
	// The parent directories exist, which is not a conflict by itself.
	s.AddDirectory("/world")
	s.AddFile("/world/level.dat")
	s.AddDirectory("/world/region")
	s.AddFile("/world/region/r.0.0.mca")
	s.AddFile("/world/region/r.0.1.mca")

	got := s.Result()
	assert.Equal(t, []string{"world/level.dat", "world/region/r.0.0.mca"}, got.Overwrites)
	assert.Equal(t, 2, got.TotalOverwrites)
	assert.Empty(t, got.Blocking)
	assert.Equal(t, 0, got.TotalBlocking)
}

func TestConflictScannerPathsAreRelativeToTheDestination(t *testing.T) {
	s, _ := scannerFor("/backup/world", map[string]pathState{
		"/backup/world":                  pathDirectory,
		"/backup/world/world":            pathDirectory,
		"/backup/world/world/level.dat":  pathOccupied,
		"/backup/world/world/other.file": pathMissing,
	})
	s.AddFile("/backup/world/world/level.dat")
	s.AddFile("/backup/world/world/other.file")

	assert.Equal(t, []string{"world/level.dat"}, s.Result().Overwrites)
}

func TestConflictScannerFileOverDirectoryBlocks(t *testing.T) {
	s, _ := scannerFor("/", map[string]pathState{"/data": pathDirectory})
	s.AddFile("/data")

	got := s.Result()
	assert.Equal(t, []string{"data"}, got.Blocking)
	assert.Equal(t, 1, got.TotalBlocking)
	assert.Empty(t, got.Overwrites)
}

func TestConflictScannerDirectoryOverFileBlocks(t *testing.T) {
	s, _ := scannerFor("/", map[string]pathState{"/data": pathOccupied})
	s.AddDirectory("/data")

	assert.Equal(t, []string{"data"}, s.Result().Blocking)
}

func TestConflictScannerFileInsideExistingFileBlocks(t *testing.T) {
	s, _ := scannerFor("/", map[string]pathState{"/a": pathOccupied})
	// "a" is a file, so neither entry below it can be created. The file is
	// only reported once.
	s.AddFile("/a/b.txt")
	s.AddFile("/a/c/d.txt")
	s.AddDirectory("/a/c")

	got := s.Result()
	assert.Equal(t, []string{"a"}, got.Blocking)
	assert.Equal(t, 1, got.TotalBlocking)
	assert.Empty(t, got.Overwrites)
}

func TestConflictScannerNestedConflicts(t *testing.T) {
	s, _ := scannerFor("/", map[string]pathState{
		"/a":         pathDirectory,
		"/a/b":       pathDirectory,
		"/a/b/c.txt": pathOccupied,
		"/a/d":       pathOccupied,
	})
	s.AddFile("/a/b/c.txt")
	s.AddFile("/a/d/e.txt")

	got := s.Result()
	assert.Equal(t, []string{"a/b/c.txt"}, got.Overwrites)
	assert.Equal(t, []string{"a/d"}, got.Blocking)
}

func TestConflictScannerSkipsLookupsBelowMissingDirectories(t *testing.T) {
	s, fp := scannerFor("/", map[string]pathState{})
	s.AddFile("/new/deep/er/file.txt")
	s.AddFile("/new/deep/er/other.txt")

	assert.Equal(t, extractConflicts{}, s.Result())
	// Only the first missing directory is ever looked at.
	assert.Equal(t, map[string]int{"/new": 1}, fp.calls)
}

func TestConflictScannerLooksAtEachDirectoryOnce(t *testing.T) {
	s, fp := scannerFor("/", map[string]pathState{
		"/a":   pathDirectory,
		"/a/b": pathDirectory,
	})
	for i := 0; i < 5; i++ {
		s.AddFile("/a/b/" + string(rune('a'+i)))
	}

	assert.Equal(t, 1, fp.calls["/a"])
	assert.Equal(t, 1, fp.calls["/a/b"])
}

func TestConflictScannerExistingPathsAreNotConflictsForSymlinks(t *testing.T) {
	s, _ := scannerFor("/", map[string]pathState{"/link": pathOccupied, "/dir": pathDirectory})
	s.AddSymlink("/link")
	s.AddSymlink("/dir")

	assert.Equal(t, extractConflicts{}, s.Result())
}

func TestConflictScannerSymlinkBelowFileBlocks(t *testing.T) {
	s, _ := scannerFor("/", map[string]pathState{"/a": pathOccupied})
	s.AddSymlink("/a/link")

	assert.Equal(t, []string{"a"}, s.Result().Blocking)
}

func TestConflictScannerUnreadablePathsBlock(t *testing.T) {
	fp := &fakeProbe{
		states: map[string]pathState{"/a": pathDirectory},
		errors: map[string]error{"/a/b": errors.New("outside of the server root")},
	}
	s := newConflictScanner("/", fp.probe, maxReportedConflicts)
	s.AddFile("/a/b/c.txt")
	s.AddFile("/a/b")

	assert.Equal(t, []string{"a/b"}, s.Result().Blocking)
}

func TestConflictScannerLimitsTheReportedPathsButCountsAll(t *testing.T) {
	states := map[string]pathState{}
	s := newConflictScanner("/", func(p string) (pathState, error) { return states[p], nil }, 3)
	for i := 0; i < 10; i++ {
		p := "/f" + string(rune('0'+i))
		states[p] = pathOccupied
		s.AddFile(p)
	}

	got := s.Result()
	assert.Len(t, got.Overwrites, 3)
	assert.Equal(t, 10, got.TotalOverwrites)
}
