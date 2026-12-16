package server

import (
	"runtime"

	"emperror.dev/errors"
	"golang.org/x/sync/errgroup"

	"github.com/pterodactyl/wings/internal/ufs"
	"github.com/pterodactyl/wings/parser"
)

// UpdateConfigurationFiles updates all the defined configuration files for
// a server automatically to ensure that they always use the specified values.
func (s *Server) UpdateConfigurationFiles() {
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())

	s.Log().Debug("acquiring process configuration files...")
	files := s.ProcessConfiguration().ConfigurationFiles
	s.Log().Debug("acquired process configuration files")
	for _, cf := range files {
		f := cf

		g.Go(func() error {
			// Carry on with the other files if updating this one panics.
			defer func() {
				if r := recover(); r != nil {
					s.Log().WithField("file_name", f.FileName).WithField("panic", r).Error("recovered from panic while updating configuration file")
				}
			}()

			if f.Parser == parser.File {
				if _, err := s.Filesystem().UnixFS().Stat(f.FileName); errors.Is(err, ufs.ErrNotExist) {
					s.Log().WithField("file_name", f.FileName).Debug("skipping text configuration file that does not exist yet")
					return nil
				}
			}

			// Writes to the file count against the server's disk limit.
			file, err := s.Filesystem().Touch(f.FileName, ufs.O_RDWR|ufs.O_CREATE)
			if err != nil {
				s.Log().WithField("file_name", f.FileName).WithField("error", err).Error("failed to open file for configuration")
				return nil
			}
			closed := false
			defer func() {
				if !closed {
					_ = file.Close()
				}
			}()

			if err := f.Parse(file); err != nil {
				s.Log().WithField("error", err).Error("failed to parse and update server configuration file")
			}
			closed = true
			if err := file.Close(); err != nil {
				s.Log().WithField("file_name", f.FileName).WithField("error", err).Error("failed to close configuration file")
			}
			if err := s.Filesystem().Chown(f.FileName); err != nil {
				s.Log().WithField("file_name", f.FileName).WithField("error", err).Warn("failed to set the owner of configuration file")
			}

			s.Log().WithField("file_name", f.FileName).Debug("finished processing server configuration file")
			return nil
		})
	}

	_ = g.Wait()
}
