package filesystem

import (
	"errors"
	"path"
	"strings"
)

var (
	// ErrInvalidDestination is returned when the destination of an extraction
	// cannot be used as a path at all.
	ErrInvalidDestination = errors.New("filesystem: the extraction destination is not valid")
	// ErrDestinationOutsideRoot is returned when the destination of an
	// extraction would resolve to a location outside of the server directory.
	ErrDestinationOutsideRoot = errors.New("filesystem: the extraction destination is outside of the server directory")
	// ErrDestinationNotDirectory is returned when the destination of an
	// extraction exists but is not a directory.
	ErrDestinationNotDirectory = errors.New("filesystem: the extraction destination is not a directory")
	// ErrEntryOutsideDestination is returned when an archive contains an entry
	// that would be written outside of the extraction destination.
	ErrEntryOutsideDestination = errors.New("filesystem: the archive contains an entry that would be extracted outside of the destination")
)

// maxReportedConflicts is the most paths that are returned for each kind of
// conflict. Every conflict is still counted.
const maxReportedConflicts = 100

// resolveExtractDestination returns the absolute path, from the root of the
// server, of the directory an archive is extracted into.
//
// dir is the directory the request is made from and is the destination when
// none is provided. A destination starting with a slash is relative to the
// root of the server, any other destination is relative to dir. A destination
// that climbs above the root of the server is rejected rather than being
// clamped to the root.
func resolveExtractDestination(dir, destination string) (string, error) {
	if len(destination) > maxArchiveEntryNameLength || strings.ContainsRune(destination, 0) {
		return "", ErrInvalidDestination
	}

	base := path.Clean("/" + strings.ReplaceAll(dir, "\\", "/"))
	if strings.TrimSpace(destination) == "" {
		return base, nil
	}

	var segments []string
	if !strings.HasPrefix(destination, "/") {
		for _, s := range strings.Split(base, "/") {
			if s != "" {
				segments = append(segments, s)
			}
		}
	}
	for _, s := range strings.Split(destination, "/") {
		switch s {
		case "", ".":
		case "..":
			if len(segments) == 0 {
				return "", ErrDestinationOutsideRoot
			}
			segments = segments[:len(segments)-1]
		default:
			segments = append(segments, s)
		}
	}
	return "/" + strings.Join(segments, "/"), nil
}

// entryEscapesDestination reports whether an entry with the given name in an
// archive would be written outside of the directory it is extracted into.
func entryEscapesDestination(name string) bool {
	depth := 0
	for _, s := range strings.Split(name, "/") {
		switch s {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return true
			}
		default:
			depth++
		}
	}
	return false
}

// relativePath returns p relative to base, where both are absolute paths.
func relativePath(base, p string) string {
	if base == "/" {
		return strings.TrimPrefix(p, "/")
	}
	return strings.TrimPrefix(p, base+"/")
}

type pathState uint8

const (
	// pathMissing is a path where nothing exists.
	pathMissing pathState = iota
	// pathDirectory is a directory, or a symlink that resolves to one.
	pathDirectory
	// pathOccupied is anything else, such as a file or a symlink to a file.
	pathOccupied
)

// pathProbe looks at what currently exists at an absolute path of the server.
type pathProbe func(p string) (pathState, error)

// extractConflicts describes what an extraction would run into.
type extractConflicts struct {
	// Overwrites are the existing entries that would be replaced.
	Overwrites      []string
	TotalOverwrites int
	// Blocking are the existing entries that cannot be replaced, because the
	// archive needs a file where there is a directory or the reverse. These
	// can not be authorized by overwriting.
	Blocking      []string
	TotalBlocking int
}

// conflictScanner collects the conflicts between the entries of an archive,
// which are passed in as absolute paths, and what already exists. It only reads
// from the filesystem.
type conflictScanner struct {
	dest  string
	probe pathProbe
	limit int

	// states remembers the directories that were already looked at.
	states  map[string]pathState
	blocked map[string]struct{}
	result  extractConflicts
}

func newConflictScanner(dest string, probe pathProbe, limit int) *conflictScanner {
	return &conflictScanner{
		dest:    dest,
		probe:   probe,
		limit:   limit,
		states:  make(map[string]pathState),
		blocked: make(map[string]struct{}),
	}
}

// Result returns everything found so far.
func (s *conflictScanner) Result() extractConflicts {
	return s.result
}

func (s *conflictScanner) state(p string) (pathState, error) {
	if st, ok := s.states[p]; ok {
		return st, nil
	}
	st, err := s.probe(p)
	if err != nil {
		return pathOccupied, err
	}
	s.states[p] = st
	return st, nil
}

func (s *conflictScanner) addBlocking(p string) {
	if _, ok := s.blocked[p]; ok {
		return
	}
	s.blocked[p] = struct{}{}
	s.result.TotalBlocking++
	if len(s.result.Blocking) < s.limit {
		s.result.Blocking = append(s.result.Blocking, relativePath(s.dest, p))
	}
}

func (s *conflictScanner) addOverwrite(p string) {
	s.result.TotalOverwrites++
	if len(s.result.Overwrites) < s.limit {
		s.result.Overwrites = append(s.result.Overwrites, relativePath(s.dest, p))
	}
}

// checkParents looks at the directories between the destination and p. When one
// of them exists but is not a directory the entry can never be extracted, and
// that directory is recorded as blocking. A missing directory means that
// nothing deeper can exist either.
func (s *conflictScanner) checkParents(p string) (exist bool, ok bool) {
	dir := path.Dir(p)
	if dir == s.dest {
		return true, true
	}
	current := s.dest
	for _, segment := range strings.Split(relativePath(s.dest, dir), "/") {
		current = path.Join(current, segment)
		st, err := s.state(current)
		if err != nil || st == pathOccupied {
			s.addBlocking(current)
			return false, false
		}
		if st == pathMissing {
			return false, true
		}
	}
	return true, true
}

// AddFile records a regular file that would be written to p.
func (s *conflictScanner) AddFile(p string) {
	exist, ok := s.checkParents(p)
	if !ok || !exist {
		return
	}
	st, err := s.probe(p)
	switch {
	case err != nil, st == pathDirectory:
		s.addBlocking(p)
	case st == pathOccupied:
		s.addOverwrite(p)
	}
}

// AddDirectory records a directory that would be created at p. A directory that
// already exists is merged into, so it is not a conflict.
func (s *conflictScanner) AddDirectory(p string) {
	exist, ok := s.checkParents(p)
	if !ok || !exist {
		return
	}
	if st, err := s.probe(p); err != nil || st == pathOccupied {
		s.addBlocking(p)
	}
}

// AddSymlink records a symlink that would be created at p. Extraction leaves a
// path that already exists alone when it is given a symlink, so only the
// parents of the symlink can conflict.
func (s *conflictScanner) AddSymlink(p string) {
	s.checkParents(p)
}
