package filesystem

import (
	"os"
	"path"
	"path/filepath"
	"strings"
)

// maxSymlinkHops matches Linux's MAXSYMLINKS limit when resolving symlinks
// inside the server root for denylist checks.
const maxSymlinkHops = 40

// IsIgnored checks if any of the given paths (or their symlink-resolved targets
// inside the server root) match the server's file denylist.
func (fs *Filesystem) IsIgnored(paths ...string) error {
	if !fs.hasDenylist {
		return nil
	}
	for _, p := range paths {
		if fs.matchesDenylist(p) {
			return &Error{code: ErrCodeDenylistFile, path: p, resolved: p}
		}
		if resolved := fs.resolveInRoot(p); resolved != "" && fs.matchesDenylist(resolved) {
			return &Error{code: ErrCodeDenylistFile, path: p, resolved: resolved}
		}
	}
	return nil
}

func (fs *Filesystem) matchesDenylist(p string) bool {
	// Match against the cleaned path the filesystem will use. A trailing slash is
	// kept so that it still matches patterns for directories.
	cleaned := path.Clean("/" + filepath.ToSlash(p))
	if strings.HasSuffix(p, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return fs.denylist.MatchesPath(cleaned)
}

// resolveInRoot returns the server-relative path that p refers to after
// following relative symlinks within the server root. Resolution stops at
// missing components, absolute symlinks (which os.Root refuses), or after
// maxSymlinkHops links.
func (fs *Filesystem) resolveInRoot(p string) string {
	r, err := fs.openRoot()
	if err != nil {
		return ""
	}
	cleaned := path.Clean("/" + filepath.ToSlash(p))
	trailingSlash := strings.HasSuffix(p, "/") && cleaned != "/"
	rest := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	var done []string
	hops := 0
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(done) > 0 {
				done = done[:len(done)-1]
			}
			continue
		}
		cur := path.Join(append(done, part)...)
		st, err := r.Lstat(cur)
		if err != nil {
			done = append(append(done, part), rest...)
			break
		}
		if st.Mode()&os.ModeSymlink == 0 {
			done = append(done, part)
			continue
		}
		target, err := r.Readlink(cur)
		hops++
		if err != nil || path.IsAbs(target) || hops > maxSymlinkHops {
			done = append(append(done, part), rest...)
			break
		}
		rest = append(strings.Split(target, "/"), rest...)
	}
	out := "/" + path.Join(done...)
	if trailingSlash && out != "/" {
		out += "/"
	}
	return out
}
