package shard

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"instant-suggest/internal/popularity"
)

// whole is a one-range table, so the manifest tests are about spans,
// not routing.
const wholeTable = `"table_version":1,"ranges":[{"lo":"","hi":"","shard":"all"}]`

func TestReadManifestErrors(t *testing.T) {
	t.Parallel()

	ok := `{"build_id":"b",` + wholeTable + `,"corpus":"b/p.jsonl","shards":{"all":{"spans":[{"offset":10,"length":5}],"entries":1}},"short_prefix":"b/s.json"}`
	fsys := fstest.MapFS{
		"ok.json":        {Data: []byte(ok)},
		"bad.json":       {Data: []byte(`{`)},
		"nobuild.json":   {Data: []byte(strings.Replace(ok, `"build_id":"b",`, "", 1))},
		"badtable.json":  {Data: []byte(strings.Replace(ok, `"table_version":1`, `"table_version":0`, 1))},
		"nocorpus.json":  {Data: []byte(strings.Replace(ok, `"corpus":"b/p.jsonl",`, "", 1))},
		"escape.json":    {Data: []byte(strings.Replace(ok, `"b/p.jsonl"`, `"../p.jsonl"`, 1))},
		"absolute.json":  {Data: []byte(strings.Replace(ok, `"b/s.json"`, `"/b/s.json"`, 1))},
		"nopart.json":    {Data: []byte(strings.Replace(ok, `"all":`, `"other":`, 1))},
		"extrapart.json": {Data: []byte(strings.Replace(ok, `"shards":{`, `"shards":{"other":{"spans":[],"entries":0},`, 1))},
		"emptyspan.json": {Data: []byte(strings.Replace(ok, `"length":5`, `"length":0`, 1))},
		"negative.json":  {Data: []byte(strings.Replace(ok, `"offset":10`, `"offset":-1`, 1))},
		"overlap.json": {Data: []byte(strings.Replace(ok, `{"offset":10,"length":5}],"entries":1`,
			`{"offset":10,"length":5},{"offset":12,"length":5}],"entries":2`, 1))},
		"nospans.json":   {Data: []byte(strings.Replace(ok, `[{"offset":10,"length":5}]`, `[]`, 1))},
		"noentries.json": {Data: []byte(strings.Replace(ok, `"entries":1`, `"entries":0`, 1))},
	}

	for _, name := range []string{
		"missing.json", "bad.json", "nobuild.json", "badtable.json", "nocorpus.json", "escape.json",
		"absolute.json", "nopart.json", "extrapart.json", "emptyspan.json", "negative.json",
		"overlap.json", "nospans.json", "noentries.json",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := ReadManifest(fsys, name); err == nil {
				t.Errorf("ReadManifest(%s) = nil error, want one", name)
			}
		})
	}

	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		m, err := ReadManifest(fsys, "ok.json")
		if err != nil {
			t.Fatalf("ReadManifest(ok.json) = %v, want no error", err)
		}
		if m.Corpus != "b/p.jsonl" || m.ShortPrefix != "b/s.json" || m.Parts["all"].Entries != 1 {
			t.Errorf("ReadManifest(ok.json) = %+v, want corpus b/p.jsonl, short prefix b/s.json, 1 entry", m)
		}
	})
}

// noSeekFS serves files that can only be read from the start.
type noSeekFS struct{ fstest.MapFS }

type noSeekFile struct{ fs.File }

func (f noSeekFS) Open(name string) (fs.File, error) {
	file, err := f.MapFS.Open(name)
	if err != nil {
		return nil, err
	}
	return noSeekFile{file}, nil
}

func TestManifestEntriesErrors(t *testing.T) {
	t.Parallel()

	corpus := header + "\n" + entry("car", 1) + "\n" + entry("dog", 2) + "\n"
	start := int64(len(header) + 1)
	length := int64(len(corpus)) - start
	fsys := fstest.MapFS{"b/p.jsonl": {Data: []byte(corpus)}}
	manifest := func(spans ...Span) *Manifest {
		return &Manifest{
			BuildID:     "b",
			Table:       Table{Version: 1, Ranges: []Assignment{{Range{"", ""}, "all"}}},
			Corpus:      "b/p.jsonl",
			Parts:       map[ID]Part{"all": {Spans: spans, Entries: 2}},
			ShortPrefix: "b/s.json",
		}
	}

	tests := map[string]struct {
		m       *Manifest
		fsys    fs.FS
		id      ID
		wantErr error
		wantMsg string
	}{
		"span past the end":  {m: manifest(Span{start, length + 1}), fsys: fsys, id: "all", wantMsg: "runs past the end"},
		"span inside a line": {m: manifest(Span{start + 3, length - 3}), fsys: fsys, id: "all", wantMsg: "b/p.jsonl["},
		"shard not in table": {m: manifest(Span{start, length}), fsys: fsys, id: "other", wantMsg: "not in table version 1"},
		"missing corpus":     {m: manifest(Span{start, length}), fsys: fstest.MapFS{}, id: "all", wantErr: fs.ErrNotExist},
		"files cannot seek":  {m: manifest(Span{start, length}), fsys: noSeekFS{fsys}, id: "all", wantErr: errNotSeekable},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				n   int
				err error
			)
			for _, e := range tc.m.Entries(tc.fsys, tc.id) {
				if e != nil {
					err = e
					break
				}
				n++
			}
			if err == nil {
				t.Fatalf("Entries(%s) = nil error, want one", tc.id)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("Entries(%s) error = %v, want %v", tc.id, err, tc.wantErr)
			}
			if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("Entries(%s) error = %v, want one containing %q", tc.id, err, tc.wantMsg)
			}
			if name == "span past the end" && n != 0 {
				t.Errorf("Entries(%s) yielded %d entries before rejecting the span, want none", tc.id, n)
			}
		})
	}

	t.Run("spans read in order", func(t *testing.T) {
		t.Parallel()

		carEnd := start + int64(len(entry("car", 1))) + 1
		m := manifest(Span{start, carEnd - start}, Span{carEnd, int64(len(corpus)) - carEnd})
		var got []popularity.Entry
		for e, err := range m.Entries(fsys, "all") {
			if err != nil {
				t.Fatalf("Entries(all) error = %v", err)
			}
			got = append(got, e)
		}
		if len(got) != 2 || got[0].Query != "car" || got[1].Query != "dog" {
			t.Errorf("Entries(all) = %v, want car then dog", got)
		}
	})
}
