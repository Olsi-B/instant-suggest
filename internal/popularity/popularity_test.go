package popularity

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

const headerLine = `{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z"}`

// writeFile writes lines to a file in the test's temp directory and
// returns its path.
func writeFile(t *testing.T, lines ...string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "popularity.jsonl")
	var body []byte
	for _, line := range lines {
		body = append(body, line...)
		body = append(body, '\n')
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("WriteFile(%q) = %v, want no error", path, err)
	}
	return path
}

// collect drains All, returning the entries yielded before any error
// along with that error.
func collect(seq func(func(Entry, error) bool)) ([]Entry, error) {
	var (
		got []Entry
		bad error
	)
	for e, err := range seq {
		if err != nil {
			bad = err
			break
		}
		got = append(got, e)
	}
	return got, bad
}

func TestAll(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lines   []string
		want    []Entry
		wantErr bool
	}{
		"header followed by entries": {
			lines: []string{headerLine, `{"q":"car","score":9}`, `{"q":"cat","score":4}`},
			want:  []Entry{{Query: "car", Score: 9}, {Query: "cat", Score: 4}},
		},
		"file with no header line": {
			lines: []string{`{"q":"car","score":9}`},
			want:  []Entry{{Query: "car", Score: 9}},
		},
		"blank and whitespace-only lines are skipped": {
			lines: []string{headerLine, "", `{"q":"car","score":9}`, "   ", `{"q":"cat","score":4}`},
			want:  []Entry{{Query: "car", Score: 9}, {Query: "cat", Score: 4}},
		},
		"empty file yields nothing": {
			lines: nil,
			want:  nil,
		},
		"header only yields nothing": {
			lines: []string{headerLine},
			want:  nil,
		},
		"entry with no score defaults to zero": {
			lines: []string{`{"q":"car"}`},
			want:  []Entry{{Query: "car", Score: 0}},
		},
		"malformed line ends iteration after the entries before it": {
			lines:   []string{headerLine, `{"q":"car","score":9}`, `{not json`, `{"q":"cat","score":4}`},
			want:    []Entry{{Query: "car", Score: 9}},
			wantErr: true,
		},
		"entry missing its query field is an error": {
			lines:   []string{headerLine, `{"score":9}`},
			want:    nil,
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := writeFile(t, tc.lines...)
			got, err := collect(All(path))

			if (err != nil) != tc.wantErr {
				t.Fatalf("All(%q) error = %v, want error presence %v", path, err, tc.wantErr)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("All(%q) yielded %v, want %v", path, got, tc.want)
			}
			for i := range got {
				if got[i].Query != tc.want[i].Query || got[i].Score != tc.want[i].Score {
					t.Errorf("All(%q) entry %d = %v, want %v", path, i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestAllMissingFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "absent.jsonl")
	got, err := collect(All(path))

	if err == nil {
		t.Fatalf("All(%q) error = nil, want an error for a missing file", path)
	}
	if got != nil {
		t.Errorf("All(%q) yielded %v, want nothing", path, got)
	}
}

// TestAllStopEarly covers the two things a caller relies on when it
// abandons an iteration: the loop really stops, and the file is left in
// a state where iterating again works.
func TestAllStopEarly(t *testing.T) {
	t.Parallel()

	path := writeFile(t, headerLine,
		`{"q":"car","score":9}`,
		`{"q":"cat","score":4}`,
		`{"q":"cow","score":1}`,
	)

	var seen int
	for _, err := range All(path) {
		if err != nil {
			t.Fatalf("All(%q) first entry error = %v, want nil", path, err)
		}
		seen++
		break
	}
	if seen != 1 {
		t.Fatalf("All(%q) yielded %d entries after a break, want 1", path, seen)
	}

	again, err := collect(All(path))
	if err != nil {
		t.Fatalf("All(%q) after an abandoned iteration = %v, want no error", path, err)
	}
	if len(again) != 3 {
		t.Errorf("All(%q) re-read yielded %d entries, want 3", path, len(again))
	}
}

func TestReadHeader(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lines   []string
		want    Header
		wantErr bool
	}{
		"header ahead of the entries": {
			lines: []string{headerLine, `{"q":"car","score":9}`},
			want: Header{
				Format:      "popularity",
				Version:     1,
				K:           10,
				GeneratedAt: "2026-08-07T00:00:00Z",
			},
		},
		"decay factor is read when recorded": {
			lines: []string{`{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z","decay_per_day":0.5}`},
			want: Header{
				Format:      "popularity",
				Version:     1,
				K:           10,
				GeneratedAt: "2026-08-07T00:00:00Z",
				DecayPerDay: 0.5,
			},
		},
		"leading blank lines are skipped": {
			lines: []string{"", headerLine},
			want: Header{
				Format:      "popularity",
				Version:     1,
				K:           10,
				GeneratedAt: "2026-08-07T00:00:00Z",
			},
		},
		"file that opens with an entry has no header": {
			lines: []string{`{"q":"car","score":9}`, headerLine},
			want:  Header{},
		},
		"empty file has no header": {
			lines: nil,
			want:  Header{},
		},
		"malformed first line is an error": {
			lines:   []string{`{not json`},
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := writeFile(t, tc.lines...)
			got, err := ReadHeader(path)

			if (err != nil) != tc.wantErr {
				t.Fatalf("ReadHeader(%q) error = %v, want error presence %v", path, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Errorf("ReadHeader(%q) = %+v, want %+v", path, got, tc.want)
			}
		})
	}
}

func TestReadHeaderMissingFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "absent.jsonl")
	if _, err := ReadHeader(path); err == nil {
		t.Errorf("ReadHeader(%q) error = nil, want an error for a missing file", path)
	}
}

func TestLoad(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lines     []string
		wantCount int
		wantErr   bool
	}{
		"header and entries": {
			lines:     []string{headerLine, `{"q":"car","score":9}`},
			wantCount: 1,
		},
		"fields the entry does not model are ignored": {
			lines:     []string{headerLine, `{"q":"car","score":9,"source":"hand-written"}`},
			wantCount: 1,
		},
		"blank lines are skipped": {
			lines:     []string{headerLine, "", `{"q":"car","score":9}`},
			wantCount: 1,
		},
		"malformed line is an error": {
			lines:   []string{headerLine, `{not json`},
			wantErr: true,
		},
		"entry missing its query field is an error": {
			lines:   []string{headerLine, `{"score":9}`},
			wantErr: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := writeFile(t, tc.lines...)
			_, entries, err := Load(path)

			if (err != nil) != tc.wantErr {
				t.Fatalf("Load(%q) error = %v, want error presence %v", path, err, tc.wantErr)
			}
			if !tc.wantErr && len(entries) != tc.wantCount {
				t.Errorf("Load(%q) returned %d entries, want %d", path, len(entries), tc.wantCount)
			}
		})
	}
}

// TestAllAgreesWithLoad guards the two readers against drifting apart
// on the fields that both of them report.
func TestAllAgreesWithLoad(t *testing.T) {
	t.Parallel()

	path := writeFile(t, headerLine,
		`{"q":"car rental","score":98213,"source":"hand-written"}`,
		`{"q":"cardigan","score":74110}`,
		`{"q":"cats","score":51002}`,
	)

	_, want, err := Load(path)
	if err != nil {
		t.Fatalf("Load(%q) = %v, want no error", path, err)
	}

	got, err := collect(All(path))
	if err != nil {
		t.Fatalf("All(%q) = %v, want no error", path, err)
	}

	if len(got) != len(want) {
		t.Fatalf("All(%q) yielded %d entries, Load returned %d", path, len(got), len(want))
	}
	for i := range got {
		if got[i].Query != want[i].Query || got[i].Score != want[i].Score {
			t.Errorf("entry %d: All = {%q, %v}, Load = {%q, %v}",
				i, got[i].Query, got[i].Score, want[i].Query, want[i].Score)
		}
	}
}

func TestAllFiles(t *testing.T) {
	t.Parallel()

	first := writeFile(t, headerLine, `{"q":"car","score":9}`, `{"q":"cat","score":4}`)
	second := writeFile(t, headerLine, `{"q":"cow","score":1}`)

	tests := map[string]struct {
		paths []string
		want  []Entry
	}{
		"no paths": {
			paths: nil,
		},
		"one file behaves like All": {
			paths: []string{first},
			want:  []Entry{{Query: "car", Score: 9}, {Query: "cat", Score: 4}},
		},
		"entries follow the order of the paths": {
			paths: []string{second, first},
			want:  []Entry{{Query: "cow", Score: 1}, {Query: "car", Score: 9}, {Query: "cat", Score: 4}},
		},
		"a file repeated is read twice": {
			paths: []string{second, second},
			want:  []Entry{{Query: "cow", Score: 1}, {Query: "cow", Score: 1}},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := collect(AllFiles(tc.paths...))
			if err != nil {
				t.Fatalf("AllFiles(%q) = %v, want no error", tc.paths, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("AllFiles(%q) yielded %v, want %v", tc.paths, got, tc.want)
			}
			for i, want := range tc.want {
				if got[i].Query != want.Query || got[i].Score != want.Score {
					t.Errorf("AllFiles(%q) entry %d = %v, want %v", tc.paths, i, got[i], want)
				}
			}
		})
	}
}

// TestAllFilesStopsAtFirstError pins the contract that a failure ends
// the whole iteration: the files after a bad one are not read, and the
// entries before it are still delivered.
func TestAllFilesStopsAtFirstError(t *testing.T) {
	t.Parallel()

	good := writeFile(t, headerLine, `{"q":"car","score":9}`)
	absent := filepath.Join(t.TempDir(), "absent.jsonl")

	t.Run("bad file first", func(t *testing.T) {
		t.Parallel()

		paths := []string{absent, good}
		got, err := collect(AllFiles(paths...))
		if err == nil {
			t.Fatalf("AllFiles(%q) error = nil, want an error for a missing file", paths)
		}
		if got != nil {
			t.Errorf("AllFiles(%q) yielded %v, want nothing: the good file is past the failure", paths, got)
		}
	})

	t.Run("bad file last", func(t *testing.T) {
		t.Parallel()

		paths := []string{good, absent}
		got, err := collect(AllFiles(paths...))
		if err == nil {
			t.Fatalf("AllFiles(%q) error = nil, want an error for a missing file", paths)
		}
		want := Entry{Query: "car", Score: 9}
		if len(got) != 1 || got[0].Query != want.Query || got[0].Score != want.Score {
			t.Errorf("AllFiles(%q) yielded %v before the error, want just %v", paths, got, want)
		}
	})
}

// TestAllFilesStopEarly covers a consumer abandoning the iteration part
// way through the first file: the later file must go unread.
func TestAllFilesStopEarly(t *testing.T) {
	t.Parallel()

	first := writeFile(t, headerLine, `{"q":"car","score":9}`, `{"q":"cat","score":4}`)
	second := writeFile(t, headerLine, `{"q":"cow","score":1}`)

	var seen []Entry
	for entry, err := range AllFiles(first, second) {
		if err != nil {
			t.Fatalf("AllFiles(%q, %q) first entry error = %v, want nil", first, second, err)
		}
		seen = append(seen, entry)
		break
	}
	if len(seen) != 1 || seen[0].Query != "car" {
		t.Fatalf("AllFiles(%q, %q) yielded %v after a break, want just car", first, second, seen)
	}
}

func TestFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	corpus := filepath.Join(dir, "popularity.jsonl")
	other := filepath.Join(dir, "another.jsonl")
	for _, path := range []string{corpus, other} {
		if err := os.WriteFile(path, []byte(headerLine+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(%q) = %v, want no error", path, err)
		}
	}
	// Neither of these is a corpus: one has the wrong extension, and
	// the other is a directory that merely ends in one.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignored\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(notes.txt) = %v, want no error", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "nested.jsonl"), 0o700); err != nil {
		t.Fatalf("Mkdir(nested.jsonl) = %v, want no error", err)
	}

	t.Run("directory yields its jsonl files in lexical order", func(t *testing.T) {
		t.Parallel()

		got, err := Files(dir)
		if err != nil {
			t.Fatalf("Files(%q) = %v, want no error", dir, err)
		}
		want := []string{other, corpus}
		if !slices.Equal(got, want) {
			t.Errorf("Files(%q) = %v, want %v", dir, got, want)
		}
	})

	t.Run("a file stands for itself", func(t *testing.T) {
		t.Parallel()

		got, err := Files(corpus)
		if err != nil {
			t.Fatalf("Files(%q) = %v, want no error", corpus, err)
		}
		if want := []string{corpus}; !slices.Equal(got, want) {
			t.Errorf("Files(%q) = %v, want %v", corpus, got, want)
		}
	})

	t.Run("a file keeps its path even without the extension", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "corpus.txt")
		if err := os.WriteFile(path, []byte(headerLine+"\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(%q) = %v, want no error", path, err)
		}

		got, err := Files(path)
		if err != nil {
			t.Fatalf("Files(%q) = %v, want no error", path, err)
		}
		if want := []string{path}; !slices.Equal(got, want) {
			t.Errorf("Files(%q) = %v, want %v", path, got, want)
		}
	})

	t.Run("empty directory is an error", func(t *testing.T) {
		t.Parallel()

		empty := t.TempDir()
		got, err := Files(empty)
		if err == nil {
			t.Fatalf("Files(%q) = %v, want an error for a directory with no corpus", empty, got)
		}
	})

	t.Run("missing path is an error", func(t *testing.T) {
		t.Parallel()

		absent := filepath.Join(t.TempDir(), "absent")
		if _, err := Files(absent); err == nil {
			t.Errorf("Files(%q) error = nil, want an error for a missing path", absent)
		}
	})
}

// collectLines drains Lines, returning the lines yielded before any
// error along with that error.
func collectLines(seq func(func(string, error) bool)) ([]string, error) {
	var (
		got []string
		bad error
	)
	for line, err := range seq {
		if err != nil {
			bad = err
			break
		}
		got = append(got, line)
	}
	return got, bad
}

func TestLines(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lines []string
		want  []string
	}{
		"header is yielded with the entries": {
			lines: []string{headerLine, `{"q":"car","score":9}`},
			want:  []string{headerLine, `{"q":"car","score":9}`},
		},
		"fields All would drop survive": {
			lines: []string{`{"q":"car","score":9,"extra":true}`},
			want:  []string{`{"q":"car","score":9,"extra":true}`},
		},
		"blank and whitespace-only lines are skipped": {
			lines: []string{headerLine, "", `{"q":"car","score":9}`, "   "},
			want:  []string{headerLine, `{"q":"car","score":9}`},
		},
		"surrounding space is trimmed": {
			lines: []string{"  " + headerLine + "  "},
			want:  []string{headerLine},
		},
		"a malformed line is copied as it stands": {
			lines: []string{`{not json`},
			want:  []string{`{not json`},
		},
		"empty file yields nothing": {
			lines: nil,
			want:  nil,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := writeFile(t, tc.lines...)
			got, err := collectLines(Lines(path))
			if err != nil {
				t.Fatalf("Lines(%q) error = %v, want no error", path, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Lines(%q) = %q, want %q", path, got, tc.want)
			}
		})
	}
}

func TestLinesMissingFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "absent.jsonl")
	got, err := collectLines(Lines(path))
	if err == nil {
		t.Fatalf("Lines(%q) error = nil, want an error", path)
	}
	if !os.IsNotExist(err) {
		t.Errorf("Lines(%q) error = %v, want a not-exist error", path, err)
	}
	if got != nil {
		t.Errorf("Lines(%q) yielded %q, want nothing", path, got)
	}
}

func TestLinesStopEarly(t *testing.T) {
	t.Parallel()

	path := writeFile(t, headerLine, `{"q":"car","score":9}`, `{"q":"cat","score":4}`)

	var got []string
	for line, err := range Lines(path) {
		if err != nil {
			t.Fatalf("Lines(%q) error = %v, want no error", path, err)
		}
		got = append(got, line)
		if len(got) == 2 {
			break
		}
	}

	want := []string{headerLine, `{"q":"car","score":9}`}
	if !slices.Equal(got, want) {
		t.Errorf("Lines(%q) stopped after %q, want %q", path, got, want)
	}
}

func TestDecode(t *testing.T) {
	t.Parallel()

	corpus := headerLine + "\n" + `{"q":"car","score":9}` + "\n" + `{"q":"cat","score":4}` + "\n" + `{"q":"dog","score":1}` + "\n"

	t.Run("a run of lines cut from the middle decodes alone", func(t *testing.T) {
		t.Parallel()

		start := strings.Index(corpus, `{"q":"cat"`)
		end := strings.Index(corpus, `{"q":"dog"`)
		r := io.NewSectionReader(strings.NewReader(corpus), int64(start), int64(end-start))

		got, err := collect(Decode(r, "cut"))
		if err != nil {
			t.Fatalf("Decode(cut) error = %v, want none", err)
		}
		if want := []Entry{{Query: "cat", Score: 4}}; !slices.Equal(got, want) {
			t.Errorf("Decode(cut) = %v, want %v", got, want)
		}
	})

	t.Run("errors carry the name", func(t *testing.T) {
		t.Parallel()

		_, err := collect(Decode(strings.NewReader(`{"q":"car"}`+"\n"+`{not json`), "build/x.jsonl"))
		if err == nil || !strings.HasPrefix(err.Error(), "build/x.jsonl:2:") {
			t.Errorf("Decode(bad line) error = %v, want one starting %q", err, "build/x.jsonl:2:")
		}
	})
}

func TestReadHeaderFS(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"b/header-first.jsonl":  {Data: []byte("\n" + headerLine + "\n" + `{"q":"car"}`)},
		"b/entries-first.jsonl": {Data: []byte(`{"q":"car"}` + "\n" + headerLine)},
		"b/empty.jsonl":         {Data: []byte("")},
		"b/malformed.jsonl":     {Data: []byte(`{"format":`)},
	}

	tests := map[string]struct {
		name    string
		want    Header
		wantErr string
	}{
		"header first":     {name: "b/header-first.jsonl", want: Header{Format: "popularity", Version: 1, K: 10, GeneratedAt: "2026-08-07T00:00:00Z"}},
		"entries first":    {name: "b/entries-first.jsonl"},
		"empty":            {name: "b/empty.jsonl"},
		"malformed header": {name: "b/malformed.jsonl", wantErr: "b/malformed.jsonl:1:"},
		"missing file":     {name: "b/missing.jsonl", wantErr: "file does not exist"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := ReadHeaderFS(fsys, tc.name)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ReadHeaderFS(%q) error = %v, want one containing %q", tc.name, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadHeaderFS(%q) error = %v, want none", tc.name, err)
			}
			if got != tc.want {
				t.Errorf("ReadHeaderFS(%q) = %+v, want %+v", tc.name, got, tc.want)
			}
		})
	}
}

func TestAllFS(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"b/corpus.jsonl": {Data: []byte(headerLine + "\n" + `{"q":"car","score":2}` + "\n" + `{"q":"cat","score":1}` + "\n")},
		"b/bad.jsonl":    {Data: []byte(headerLine + "\n" + `{not json` + "\n")},
	}

	got, err := collect(AllFS(fsys, "b/corpus.jsonl"))
	if err != nil {
		t.Fatalf("AllFS(b/corpus.jsonl) error = %v, want none", err)
	}
	if want := []Entry{{Query: "car", Score: 2}, {Query: "cat", Score: 1}}; !slices.Equal(got, want) {
		t.Errorf("AllFS(b/corpus.jsonl) = %+v, want %+v", got, want)
	}

	if _, err := collect(AllFS(fsys, "b/bad.jsonl")); err == nil || !strings.HasPrefix(err.Error(), "b/bad.jsonl:2:") {
		t.Errorf("AllFS(b/bad.jsonl) error = %v, want one starting %q", err, "b/bad.jsonl:2:")
	}
	if _, err := collect(AllFS(fsys, "b/missing.jsonl")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("AllFS(b/missing.jsonl) error = %v, want %v", err, fs.ErrNotExist)
	}
}
