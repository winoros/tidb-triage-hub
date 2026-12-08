// Package localpath resolves filesystem paths for the workbench and publisher.
package localpath

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Abs makes a filesystem path absolute. Windows resolves rooted and drive-relative
// names against their volume. On Unix, preserve link/../ for filesystem traversal.
func Abs(path string) (string, error) {
	if runtime.GOOS == "windows" {
		return filepath.Abs(path)
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(cwd, string(filepath.Separator)) + string(filepath.Separator) + path, nil
}

// Existing returns the physical absolute path of an existing file or directory.
// Make relative paths absolute first: even the working directory may be a symlink.
func Existing(path string) (string, error) {
	abs, err := Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}
