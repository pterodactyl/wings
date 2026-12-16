package filesystem

import (
	"encoding/json"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/gabriel-vasile/mimetype"
)

type Stat struct {
	os.FileInfo
	Mimetype string
}

func (s *Stat) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Name      string `json:"name"`
		Created   string `json:"created"`
		Modified  string `json:"modified"`
		Mode      string `json:"mode"`
		ModeBits  string `json:"mode_bits"`
		Size      int64  `json:"size"`
		Directory bool   `json:"directory"`
		File      bool   `json:"file"`
		Symlink   bool   `json:"symlink"`
		Mime      string `json:"mime"`
	}{
		Name:     s.Name(),
		Created:  s.CTime().Format(time.RFC3339),
		Modified: s.ModTime().Format(time.RFC3339),
		Mode:     s.Mode().String(),
		// Using `&ModePerm` on the file's mode will cause the mode to only have the permission values, and nothing else.
		ModeBits:  strconv.FormatUint(uint64(s.Mode()&os.ModePerm), 8),
		Size:      s.Size(),
		Directory: s.IsDir(),
		File:      !s.IsDir(),
		Symlink:   s.Mode().Type()&os.ModeSymlink != 0,
		Mime:      s.Mimetype,
	})
}

func statFromFile(f *os.File) (Stat, error) {
	s, err := f.Stat()
	if err != nil {
		return Stat{}, err
	}
	var m *mimetype.MIME
	if s.Mode().IsRegular() {
		m, err = mimetype.DetectReader(f)
		if err != nil {
			return Stat{}, err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return Stat{}, err
		}
	}
	mime := "application/octet-stream"
	if s.IsDir() {
		mime = "inode/directory"
	}
	st := Stat{
		FileInfo: s,
		Mimetype: mime,
	}
	if m != nil {
		st.Mimetype = m.String()
	}
	return st, nil
}

// Stat stats a file or folder and returns the base stat object from Go along
// with the MIME data that can be used for editing files.
func (fs *Filesystem) Stat(p string) (Stat, error) {
	clean, err := cleanRelative(p)
	if err != nil {
		return Stat{}, err
	}
	root, err := fs.openRoot()
	if err != nil {
		return Stat{}, err
	}
	info, err := root.Stat(clean)
	if err != nil {
		return Stat{}, mapRootError(p, err)
	}
	if info.IsDir() {
		return Stat{FileInfo: info, Mimetype: "inode/directory"}, nil
	}
	if !info.Mode().IsRegular() {
		return Stat{FileInfo: info, Mimetype: "application/octet-stream"}, nil
	}
	f, err := fs.openRegular(clean)
	if err != nil {
		return Stat{}, mapRootError(p, err)
	}
	defer f.Close()
	st, err := statFromFile(f)
	if err != nil {
		return Stat{}, err
	}
	return st, nil
}

// StatInfo returns os.FileInfo for p (following symlinks inside the root) without
// opening the file or detecting its MIME type.
func (fs *Filesystem) StatInfo(p string) (os.FileInfo, error) {
	clean, err := cleanRelative(p)
	if err != nil {
		return nil, err
	}
	root, err := fs.openRoot()
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(clean)
	return info, mapRootError(p, err)
}

// Lstat returns os.FileInfo for p without following a final symbolic link.
func (fs *Filesystem) Lstat(p string) (os.FileInfo, error) {
	clean, err := cleanRelative(p)
	if err != nil {
		return nil, err
	}
	root, err := fs.openRoot()
	if err != nil {
		return nil, err
	}
	info, err := root.Lstat(clean)
	return info, mapRootError(p, err)
}
