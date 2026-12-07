package filesystem

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// extractEntry is an entry of an archive built by a test. A name ending in a
// slash is a directory.
type extractEntry struct {
	name string
	body string
	link string
}

func buildExtractTarGz(t *testing.T, entries ...extractEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644}
		switch {
		case e.link != "":
			h.Typeflag = tar.TypeSymlink
			h.Linkname = e.link
			h.Mode = 0o777
		case e.name[len(e.name)-1] == '/':
			h.Typeflag = tar.TypeDir
			h.Mode = 0o755
		default:
			h.Typeflag = tar.TypeReg
			h.Size = int64(len(e.body))
		}
		require.NoError(t, tw.WriteHeader(h))
		if h.Typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func buildExtractZip(t *testing.T, entries ...extractEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.Create(e.name)
		require.NoError(t, err)
		if e.name[len(e.name)-1] != '/' {
			_, err = w.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func serverPath(rfs *rootFs, p string) string {
	return filepath.Join(rfs.root, "server", p)
}

func readServerFile(t *testing.T, rfs *rootFs, p string) string {
	t.Helper()
	b, err := os.ReadFile(serverPath(rfs, p))
	require.NoError(t, err)
	return string(b)
}

func assertServerMissing(t *testing.T, rfs *rootFs, p string) {
	t.Helper()
	_, err := os.Lstat(serverPath(rfs, p))
	assert.ErrorIs(t, err, os.ErrNotExist, p)
}

func worldArchive(t *testing.T) []byte {
	return buildExtractTarGz(t,
		extractEntry{name: "world/"},
		extractEntry{name: "world/level.dat", body: "new level"},
		extractEntry{name: "world/region/"},
		extractEntry{name: "world/region/r.0.0.mca", body: "new region"},
	)
}

func extract(fs *Filesystem, dir, file, destination string, overwrite bool) error {
	return fs.ExtractFile(context.Background(), ExtractOptions{
		Directory:   dir,
		File:        file,
		Destination: destination,
		Overwrite:   overwrite,
	})
}

func requireExtractConflict(t *testing.T, err error, code ErrorCode) *ExtractConflictError {
	t.Helper()
	var conflict *ExtractConflictError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, code, conflict.Code)
	return conflict
}

// Without a destination the archive is extracted next to itself.
func TestExtractFileDefaultsToTheCurrentDirectory(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("world.tar.gz", worldArchive(t)))

	require.NoError(t, extract(fs, "/", "world.tar.gz", "", false))

	assert.Equal(t, "new level", readServerFile(t, rfs, "world/level.dat"))
	assert.Equal(t, "new region", readServerFile(t, rfs, "world/region/r.0.0.mca"))
}

func TestExtractFileIntoAnExistingDirectoryKeepsUnrelatedFiles(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("world.tar.gz", worldArchive(t)))
	require.NoError(t, os.MkdirAll(serverPath(rfs, "backup/world/playerdata"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("backup/world/playerdata/player.dat", "player"))
	require.NoError(t, rfs.CreateServerFileFromString("backup/notes.txt", "notes"))

	require.NoError(t, extract(fs, "/", "world.tar.gz", "/backup", false))

	assert.Equal(t, "new level", readServerFile(t, rfs, "backup/world/level.dat"))
	assert.Equal(t, "player", readServerFile(t, rfs, "backup/world/playerdata/player.dat"))
	assert.Equal(t, "notes", readServerFile(t, rfs, "backup/notes.txt"))
	assertServerMissing(t, rfs, "world")
}

func TestExtractFileCreatesTheDestination(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("world.tar.gz", worldArchive(t)))

	require.NoError(t, extract(fs, "/", "world.tar.gz", "a/b/c", false))

	assert.Equal(t, "new level", readServerFile(t, rfs, "a/b/c/world/level.dat"))
}

// A destination without a leading slash is relative to the directory the
// archive is in, one with a leading slash is relative to the server.
func TestExtractFileResolvesTheDestination(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, os.MkdirAll(serverPath(rfs, "store"), 0o755))
	require.NoError(t, rfs.CreateServerFile("store/something.tar.gz", buildExtractTarGz(t, extractEntry{name: "plugin.yml", body: "name"})))

	require.NoError(t, extract(fs, "/store", "something.tar.gz", "something", false))
	require.NoError(t, extract(fs, "/store", "something.tar.gz", "/elsewhere/something", false))

	assert.Equal(t, "name", readServerFile(t, rfs, "store/something/plugin.yml"))
	assert.Equal(t, "name", readServerFile(t, rfs, "elsewhere/something/plugin.yml"))
}

func TestExtractFileRejectsADestinationOutsideTheServer(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t, extractEntry{name: "f.txt", body: "x"})))

	for _, destination := range []string{"..", "../outside", "/../outside", "a/../../outside"} {
		err := extract(fs, "/", "a.tar.gz", destination, true)
		assert.ErrorIs(t, err, ErrDestinationOutsideRoot, destination)
	}
	_, err := os.Stat(filepath.Join(rfs.root, "outside"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	assertServerMissing(t, rfs, "f.txt")
}

func TestExtractFileRejectsADestinationThatIsAFile(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t, extractEntry{name: "f.txt", body: "x"})))
	require.NoError(t, rfs.CreateServerFileFromString("target", "i am a file"))

	assert.ErrorIs(t, extract(fs, "/", "a.tar.gz", "target", true), ErrDestinationNotDirectory)
	assert.ErrorIs(t, extract(fs, "/", "a.tar.gz", "target/below", true), ErrDestinationNotDirectory)
	assert.Equal(t, "i am a file", readServerFile(t, rfs, "target"))
}

func TestExtractFileWithoutConflictsDoesNotNeedOverwrite(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("world.tar.gz", worldArchive(t)))
	// The directories of the archive exist, and so does a file next to them.
	require.NoError(t, os.MkdirAll(serverPath(rfs, "world/region"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("world/region/r.9.9.mca", "other"))

	require.NoError(t, extract(fs, "/", "world.tar.gz", "", false))

	assert.Equal(t, "other", readServerFile(t, rfs, "world/region/r.9.9.mca"))
	assert.Equal(t, "new level", readServerFile(t, rfs, "world/level.dat"))
}

func TestExtractFileReportsConflictsAndChangesNothing(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("world.tar.gz", worldArchive(t)))
	require.NoError(t, os.MkdirAll(serverPath(rfs, "world/region"), 0o755))
	require.NoError(t, os.MkdirAll(serverPath(rfs, "world/playerdata"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("world/level.dat", "old level"))
	require.NoError(t, rfs.CreateServerFileFromString("world/region/r.0.0.mca", "old region"))
	require.NoError(t, rfs.CreateServerFileFromString("world/playerdata/player.dat", "player"))

	err := extract(fs, "/", "world.tar.gz", "", false)

	conflict := requireExtractConflict(t, err, ErrCodeExtractConflict)
	// The directories that exist are not conflicts, only the files in them.
	assert.ElementsMatch(t, []string{"world/level.dat", "world/region/r.0.0.mca"}, conflict.Conflicts)
	assert.Equal(t, 2, conflict.Total)
	assert.Equal(t, "old level", readServerFile(t, rfs, "world/level.dat"))
	assert.Equal(t, "old region", readServerFile(t, rfs, "world/region/r.0.0.mca"))
	assert.Equal(t, "player", readServerFile(t, rfs, "world/playerdata/player.dat"))
}

// An archive with one new and one existing file extracts neither.
func TestExtractFileRejectedExtractionWritesNoNewFiles(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "new.txt", body: "new"},
		extractEntry{name: "existing.txt", body: "from archive"},
	)))
	require.NoError(t, rfs.CreateServerFileFromString("existing.txt", "mine"))

	requireExtractConflict(t, extract(fs, "/", "a.tar.gz", "", false), ErrCodeExtractConflict)

	assertServerMissing(t, rfs, "new.txt")
	assert.Equal(t, "mine", readServerFile(t, rfs, "existing.txt"))
}

func TestExtractFileOverwritesWhenAuthorized(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("world.tar.gz", worldArchive(t)))
	require.NoError(t, os.MkdirAll(serverPath(rfs, "world/playerdata"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("world/level.dat", "old level"))
	require.NoError(t, rfs.CreateServerFileFromString("world/playerdata/player.dat", "player"))

	require.NoError(t, extract(fs, "/", "world.tar.gz", "", true))

	assert.Equal(t, "new level", readServerFile(t, rfs, "world/level.dat"))
	assert.Equal(t, "new region", readServerFile(t, rfs, "world/region/r.0.0.mca"))
	assert.Equal(t, "player", readServerFile(t, rfs, "world/playerdata/player.dat"))
}

func TestExtractFileOverwritesInTheDestination(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("world.tar.gz", worldArchive(t)))
	// CreateServerFile does not create parent directories.
	require.NoError(t, os.MkdirAll(serverPath(rfs, "world"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("world/level.dat", "outside the destination"))
	require.NoError(t, os.MkdirAll(serverPath(rfs, "backup/world"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("backup/world/level.dat", "old level"))

	// The file next to the archive is not what the archive conflicts with.
	conflict := requireExtractConflict(t, extract(fs, "/", "world.tar.gz", "backup", false), ErrCodeExtractConflict)
	assert.Equal(t, []string{"world/level.dat"}, conflict.Conflicts)

	require.NoError(t, extract(fs, "/", "world.tar.gz", "backup", true))
	assert.Equal(t, "new level", readServerFile(t, rfs, "backup/world/level.dat"))
	assert.Equal(t, "outside the destination", readServerFile(t, rfs, "world/level.dat"))
}

// A file can not replace a directory, and a directory can not replace a file,
// even when overwriting is authorized.
func TestExtractFileFileOverDirectoryIsBlocked(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "new.txt", body: "new"},
		extractEntry{name: "data", body: "a file"},
	)))
	require.NoError(t, os.MkdirAll(serverPath(rfs, "data/inner"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("data/inner/keep.txt", "keep"))

	for _, overwrite := range []bool{false, true} {
		conflict := requireExtractConflict(t, extract(fs, "/", "a.tar.gz", "", overwrite), ErrCodeExtractBlocked)
		assert.Equal(t, []string{"data"}, conflict.Conflicts)
	}
	assert.Equal(t, "keep", readServerFile(t, rfs, "data/inner/keep.txt"))
	assertServerMissing(t, rfs, "new.txt")
}

func TestExtractFileDirectoryOverFileIsBlocked(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "data/"},
		extractEntry{name: "data/inner.txt", body: "inner"},
	)))
	require.NoError(t, rfs.CreateServerFileFromString("data", "i am a file"))

	for _, overwrite := range []bool{false, true} {
		conflict := requireExtractConflict(t, extract(fs, "/", "a.tar.gz", "", overwrite), ErrCodeExtractBlocked)
		assert.Equal(t, []string{"data"}, conflict.Conflicts)
	}
	assert.Equal(t, "i am a file", readServerFile(t, rfs, "data"))
}

// A file in the archive below a path that is a file can not be extracted.
func TestExtractFileNestedFileOverFileIsBlocked(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "a/b/c.txt", body: "c"},
		extractEntry{name: "a/b/d.txt", body: "d"},
	)))
	require.NoError(t, os.MkdirAll(serverPath(rfs, "a"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("a/b", "i am a file"))

	conflict := requireExtractConflict(t, extract(fs, "/", "a.tar.gz", "", true), ErrCodeExtractBlocked)
	assert.Equal(t, []string{"a/b"}, conflict.Conflicts)
	assert.Equal(t, 1, conflict.Total)
}

func TestExtractFileNestedConflictsInZipArchives(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.zip", buildExtractZip(t,
		extractEntry{name: "a/b/c.txt", body: "c"},
		extractEntry{name: "a/b/new.txt", body: "new"},
	)))
	require.NoError(t, os.MkdirAll(serverPath(rfs, "a/b"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("a/b/c.txt", "old"))

	conflict := requireExtractConflict(t, extract(fs, "/", "a.zip", "", false), ErrCodeExtractConflict)
	assert.Equal(t, []string{"a/b/c.txt"}, conflict.Conflicts)

	require.NoError(t, extract(fs, "/", "a.zip", "", true))
	assert.Equal(t, "c", readServerFile(t, rfs, "a/b/c.txt"))
	assert.Equal(t, "new", readServerFile(t, rfs, "a/b/new.txt"))
}

func TestExtractFileSingleCompressedFile(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write([]byte("from archive"))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.NoError(t, rfs.CreateServerFile("notes.txt.gz", buf.Bytes()))
	require.NoError(t, rfs.CreateServerFileFromString("notes.txt", "mine"))

	requireExtractConflict(t, extract(fs, "/", "notes.txt.gz", "", false), ErrCodeExtractConflict)
	assert.Equal(t, "mine", readServerFile(t, rfs, "notes.txt"))

	require.NoError(t, extract(fs, "/", "notes.txt.gz", "out", false))
	assert.Equal(t, "from archive", readServerFile(t, rfs, "out/notes.txt"))

	require.NoError(t, extract(fs, "/", "notes.txt.gz", "", true))
	assert.Equal(t, "from archive", readServerFile(t, rfs, "notes.txt"))
}

// An archive with the same path twice extracts, the last one is kept.
func TestExtractFileRepeatedEntriesAreExtracted(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "f.txt", body: "first"},
		extractEntry{name: "f.txt", body: "second"},
	)))

	require.NoError(t, extract(fs, "/", "a.tar.gz", "", false))

	assert.Equal(t, "second", readServerFile(t, rfs, "f.txt"))
}

// Entries that point out of the destination are refused before anything is
// written, including to places in the server that are not the destination.
func TestExtractFileRejectsEntriesOutsideTheDestination(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "fine.txt", body: "fine"},
		extractEntry{name: "../../world/level.dat", body: "escaped"},
	)))
	require.NoError(t, rfs.CreateServerFileFromString("level.dat", "mine"))

	err := extract(fs, "/", "a.tar.gz", "sandbox/inner", true)

	assert.ErrorIs(t, err, ErrEntryOutsideDestination)
	assertServerMissing(t, rfs, "sandbox")
	assertServerMissing(t, rfs, "world")
	assert.Equal(t, "mine", readServerFile(t, rfs, "level.dat"))
}

func TestExtractFileAbsoluteEntryPathsStayInTheDestination(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "/etc/passwd", body: "entry"},
	)))

	require.NoError(t, extract(fs, "/", "a.tar.gz", "sandbox", false))

	assert.Equal(t, "entry", readServerFile(t, rfs, "sandbox/etc/passwd"))
	assertServerMissing(t, rfs, "etc")
}

// A symlink that already exists in the destination is never written through,
// whether it points outside of the server or not.
func TestExtractFileDoesNotFollowExistingSymlinks(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })

	outside := filepath.Join(rfs.root, "outside")
	require.NoError(t, os.MkdirAll(outside, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644))
	require.NoError(t, os.Symlink(outside, serverPath(rfs, "linkdir")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret.txt"), serverPath(rfs, "linkfile")))

	require.NoError(t, rfs.CreateServerFile("dir.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "linkdir/planted.txt", body: "planted"},
	)))
	require.NoError(t, rfs.CreateServerFile("file.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "linkfile", body: "overwritten"},
	)))

	// A directory that is a link out of the server can not be extracted into.
	for _, overwrite := range []bool{false, true} {
		requireExtractConflict(t, extract(fs, "/", "dir.tar.gz", "", overwrite), ErrCodeExtractBlocked)
	}
	// A file that is a link is a conflict like any other file.
	requireExtractConflict(t, extract(fs, "/", "file.tar.gz", "", false), ErrCodeExtractConflict)
	// Overwriting is authorized, and still never reaches the target of the link.
	_ = extract(fs, "/", "file.tar.gz", "", true)

	_, err := os.Stat(filepath.Join(outside, "planted.txt"))
	assert.ErrorIs(t, err, os.ErrNotExist)
	b, err := os.ReadFile(filepath.Join(outside, "secret.txt"))
	require.NoError(t, err)
	assert.Equal(t, "secret", string(b))
}

// Symlinks in an archive are created as links, and one that already exists
// is left alone like it is when decompressing.
func TestExtractFileSymlinkEntries(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "f.txt", body: "f"},
		extractEntry{name: "link", link: "f.txt"},
	)))

	require.NoError(t, extract(fs, "/", "a.tar.gz", "dest", false))
	target, err := os.Readlink(serverPath(rfs, "dest/link"))
	require.NoError(t, err)
	assert.Equal(t, "f.txt", target)

	// A second extraction conflicts on the file only, not on the link.
	conflict := requireExtractConflict(t, extract(fs, "/", "a.tar.gz", "dest", false), ErrCodeExtractConflict)
	assert.Equal(t, []string{"f.txt"}, conflict.Conflicts)
}

func TestExtractFileMalformedArchives(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	valid := buildExtractTarGz(t,
		extractEntry{name: "one.txt", body: "one"},
		extractEntry{name: "two.txt", body: "two"},
	)
	require.NoError(t, rfs.CreateServerFile("garbage.tar.gz", []byte("this is not a gzip stream")))
	require.NoError(t, rfs.CreateServerFile("truncated.tar.gz", valid[:len(valid)/2]))
	require.NoError(t, rfs.CreateServerFile("empty.zip", []byte{}))
	require.NoError(t, rfs.CreateServerFileFromString("plain.txt", "not an archive"))

	for _, name := range []string{"garbage.tar.gz", "truncated.tar.gz", "empty.zip", "plain.txt"} {
		assert.Error(t, extract(fs, "/", name, "out", false), name)
	}
	assertServerMissing(t, rfs, "one.txt")
	assertServerMissing(t, rfs, "two.txt")
	assert.True(t, IsErrorCode(extract(fs, "/", "plain.txt", "", false), ErrCodeUnknownArchive))
}

// Files appearing after the archive was looked at are not replaced, and what
// the extraction already created is removed again.
func TestExtractFileRaceDoesNotOverwriteAndRollsBack(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t,
		extractEntry{name: "first/one.txt", body: "one"},
		extractEntry{name: "second.txt", body: "from archive"},
	)))
	opts := ExtractOptions{Directory: "/", File: "a.tar.gz", Destination: "dest"}
	dest := "/dest"

	conflicts, err := fs.scanExtractConflicts(context.Background(), opts, dest)
	require.NoError(t, err)
	require.Equal(t, 0, conflicts.TotalOverwrites)

	// Something creates a file between looking at the archive and writing it.
	require.NoError(t, os.MkdirAll(serverPath(rfs, "dest"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("dest/second.txt", "arrived late"))

	tracker := &extractTracker{}
	err = fs.extractArchive(context.Background(), opts, dest, tracker)
	requireExtractConflict(t, err, ErrCodeExtractConflict)
	fs.rollbackExtract(tracker)

	assert.Equal(t, "arrived late", readServerFile(t, rfs, "dest/second.txt"))
	assertServerMissing(t, rfs, "dest/first")
}

func TestExtractFileRollbackKeepsWhatItDidNotCreate(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, os.MkdirAll(serverPath(rfs, "existing"), 0o755))
	require.NoError(t, rfs.CreateServerFileFromString("existing/keep.txt", "keep"))

	tracker := &extractTracker{}
	require.NoError(t, fs.writeNew("/existing/new/file.txt", bytes.NewReader([]byte("abc")), 3, 0o644, tracker))
	require.NoError(t, fs.writeNew("/existing/other.txt", bytes.NewReader([]byte("abc")), 3, 0o644, tracker))
	// A file that exists is never written.
	err := fs.writeNew("/existing/keep.txt", bytes.NewReader([]byte("abc")), 3, 0o644, tracker)
	assert.ErrorIs(t, err, os.ErrExist)

	fs.rollbackExtract(tracker)

	assertServerMissing(t, rfs, "existing/new")
	assertServerMissing(t, rfs, "existing/other.txt")
	assert.Equal(t, "keep", readServerFile(t, rfs, "existing/keep.txt"))
}

// The decompress endpoint keeps replacing files in its own directory.
func TestDecompressFileStillOverwritesExistingFiles(t *testing.T) {
	fs, rfs := NewFs()
	t.Cleanup(func() { _ = os.RemoveAll(rfs.root) })
	require.NoError(t, rfs.CreateServerFile("a.tar.gz", buildExtractTarGz(t, extractEntry{name: "f.txt", body: "new"})))
	require.NoError(t, rfs.CreateServerFileFromString("f.txt", "old"))

	require.NoError(t, fs.DecompressFile(context.Background(), "/", "a.tar.gz"))

	assert.Equal(t, "new", readServerFile(t, rfs, "f.txt"))
}
