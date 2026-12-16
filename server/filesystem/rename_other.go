//go:build !linux

package filesystem

import "os"

func renameNoReplace(root *os.Root, from, to string) error {
	return root.Rename(from, to)
}
