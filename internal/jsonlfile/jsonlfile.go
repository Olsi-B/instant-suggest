// Package jsonlfile finds the JSONL files a path names, for everything
// that takes "a file, or a directory of them": popularity corpora,
// rollups, raw events.
package jsonlfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Ext is the extension a JSONL file is recognised by inside a directory.
const Ext = ".jsonl"

// ErrNoFiles is returned, wrapped with the path, for a directory that
// holds no JSONL file. A caller for which an empty directory is a valid
// input, such as a day without events, checks for it with errors.Is.
var ErrNoFiles = errors.New("directory holds no " + Ext + " file")

// In returns the JSONL files path names: path itself when it is not a
// directory, whatever its name, or every JSONL file directly inside it,
// in lexical order. Subdirectories are neither descended into nor
// returned.
//
// Inside a directory, a JSONL file is an entry named *.jsonl that is a
// regular file or a symbolic link to one; a directory or a link to one
// that merely ends in .jsonl is not. A link that cannot be resolved is
// an error. A directory holding no JSONL file is ErrNoFiles, since
// reading nothing is almost always the wrong path.
func In(path string) ([]string, error) {
	return find(path, false)
}

// Under is In at any depth: every JSONL file beneath the directory path,
// in lexical order, a directory's files and subdirectories taken
// together by name. Symbolic links to directories are not followed, so
// a walk cannot loop; path itself may be one.
func Under(path string) ([]string, error) {
	return find(path, true)
}

// find is In, or Under when recursive is set.
func find(path string, recursive bool) ([]string, error) {
	// Stat, not Lstat: a path given by name is followed even when it is
	// a link, as os.ReadDir follows it below.
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{path}, nil
	}

	found, err := appendDir(nil, path, recursive)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("%s: %w", path, ErrNoFiles)
	}
	return found, nil
}

// appendDir appends the JSONL files in dir to found, and those in its
// subdirectories when recursive is set.
func appendDir(found []string, dir string, recursive bool) ([]string, error) {
	// ReadDir sorts by name, so the files come back in the same order on
	// every run.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		p := filepath.Join(dir, entry.Name())
		switch mode := entry.Type(); {
		case mode.IsDir():
			if recursive {
				if found, err = appendDir(found, p, recursive); err != nil {
					return nil, err
				}
			}
		case filepath.Ext(p) != Ext:
		case mode.IsRegular():
			found = append(found, p)
		case mode&fs.ModeSymlink != 0:
			target, err := os.Stat(p)
			if err != nil {
				return nil, err
			}
			if target.Mode().IsRegular() {
				found = append(found, p)
			}
		}
	}
	return found, nil
}
