//go:build linux

package filesystem

import (
	"errors"
	"os"
	"path"

	"golang.org/x/sys/unix"
)

// renameNoReplace renames from to to inside root, failing with os.ErrExist if
// something is already at to, even if it was created after the caller checked.
// Falls back to root.Rename where the kernel or filesystem does not support
// RENAME_NOREPLACE.
func renameNoReplace(root *os.Root, from, to string) error {
	fromBase, toBase := path.Base(from), path.Base(to)
	if !plainName(fromBase) || !plainName(toBase) {
		return root.Rename(from, to)
	}
	linkErr := func(err error) error {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return &os.LinkError{Op: "renameat", Old: from, New: to, Err: err}
	}
	fromDir, err := openParentDir(root, path.Dir(from))
	if err != nil {
		return linkErr(err)
	}
	defer fromDir.Close()
	toDir, err := openParentDir(root, path.Dir(to))
	if err != nil {
		return linkErr(err)
	}
	defer toDir.Close()

	err = unix.Renameat2(int(fromDir.Fd()), fromBase, int(toDir.Fd()), toBase, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
		return root.Rename(from, to)
	}
	if err != nil {
		return linkErr(err)
	}
	return nil
}

func plainName(name string) bool {
	return name != "." && name != ".." && name != "/" && name != ""
}

func openParentDir(root *os.Root, dir string) (*os.File, error) {
	return root.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
}
