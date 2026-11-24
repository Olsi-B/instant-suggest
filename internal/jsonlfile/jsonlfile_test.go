package jsonlfile

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// makeTree creates each name under dir: a directory when it ends in a
// slash, an empty file otherwise.
func makeTree(t *testing.T, dir string, names ...string) {
	t.Helper()

	for _, name := range names {
		path := filepath.Join(dir, name)
		if name[len(name)-1] == '/' {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatalf("MkdirAll(%q) error = %v, want none", path, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q) error = %v, want none", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatalf("WriteFile(%q) error = %v, want none", path, err)
		}
	}
}

func TestInAndUnder(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	makeTree(t, dir,
		"b.jsonl", "a.jsonl", "notes.txt",
		// A directory that merely ends in the extension is not a file.
		"nested.jsonl/",
		"15/b.jsonl", "15/a.jsonl", "09/a.jsonl", "09/notes.txt",
		"empty/", "deep/no/files/",
	)
	join := func(names ...string) []string {
		paths := make([]string, len(names))
		for i, name := range names {
			paths[i] = filepath.Join(dir, name)
		}
		return paths
	}

	tests := map[string]struct {
		find    func(string) ([]string, error)
		path    string
		want    []string
		wantErr bool
		// wantNoFiles is whether the error is ErrNoFiles.
		wantNoFiles bool
	}{
		"In: files directly inside, in order": {find: In, path: dir, want: join("a.jsonl", "b.jsonl")},
		"Under: files at any depth, in order": {
			find: Under, path: dir,
			want: join("09/a.jsonl", "15/a.jsonl", "15/b.jsonl", "a.jsonl", "b.jsonl"),
		},
		"In: a file is itself, whatever its name":    {find: In, path: filepath.Join(dir, "notes.txt"), want: join("notes.txt")},
		"Under: a file is itself, whatever its name": {find: Under, path: filepath.Join(dir, "09/notes.txt"), want: join("09/notes.txt")},
		"In: only subdirectories":                    {find: In, path: filepath.Join(dir, "deep"), wantErr: true, wantNoFiles: true},
		"Under: subdirectories with no files":        {find: Under, path: filepath.Join(dir, "deep"), wantErr: true, wantNoFiles: true},
		"In: empty directory":                        {find: In, path: filepath.Join(dir, "empty"), wantErr: true, wantNoFiles: true},
		"Under: missing path":                        {find: Under, path: filepath.Join(dir, "missing"), wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := tc.find(tc.path)
			if (err != nil) != tc.wantErr {
				t.Fatalf("find(%q) error = %v, want error %t", tc.path, err, tc.wantErr)
			}
			if errors.Is(err, ErrNoFiles) != tc.wantNoFiles {
				t.Errorf("find(%q) error = %v, want ErrNoFiles %t", tc.path, err, tc.wantNoFiles)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("find(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}
