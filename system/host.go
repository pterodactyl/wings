package system

import (
	"bytes"
	"runtime"

	"github.com/acobaugh/osrelease"
	"golang.org/x/sys/unix"
)

// KernelVersion returns the release of the running kernel (e.g. "6.8.0-45-generic").
func KernelVersion() (string, error) {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return "", err
	}
	release := uts.Release[:]
	if i := bytes.IndexByte(release, 0); i >= 0 {
		release = release[:i]
	}
	return string(release), nil
}

// OperatingSystem returns a human-readable OS name from os-release, falling back
// to runtime.GOOS.
func OperatingSystem() (string, error) {
	if release, err := osrelease.Read(); err == nil {
		if v := release["PRETTY_NAME"]; v != "" {
			return v, nil
		}
		if v := release["NAME"]; v != "" {
			return v, nil
		}
	}
	return runtime.GOOS, nil
}
