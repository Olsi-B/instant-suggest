package shard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// ManifestFile is the name Split gives the manifest inside its output
// directory, and ShortPrefixFile the name it gives the short-prefix
// table.
const (
	ManifestFile    = "manifest.json"
	ShortPrefixFile = "short-prefix.json"
)

// Files describes one shard's slice of the corpus.
type Files struct {
	// Files are the shard's popularity files, relative to the manifest.
	Files []string `json:"files"`
	// Entries is how many entries they hold between them.
	Entries int `json:"entries"`
}

// Manifest is what one split produces: the table it was cut with, the
// files of every shard in it, and the short-prefix table, all under one
// build id. It is the unit a rollout moves — a router switches to a
// manifest only once every shard in it is serving that build.
type Manifest struct {
	BuildID string `json:"build_id"`
	// GeneratedAt is copied from the corpus header, so the manifest
	// says which offline build its scores came from.
	GeneratedAt string `json:"generated_at"`
	Table
	// Corpora is each shard's slice of the corpus, keyed by shard.
	Corpora map[ID]Files `json:"shards"`
	// ShortPrefix is the short-prefix table's path, relative to the
	// manifest.
	ShortPrefix string `json:"short_prefix"`

	// dir is where the manifest was read from, which its relative paths
	// are resolved against.
	dir string
}

// Validate reports the first inconsistency in m: an invalid table, a
// shard the table names that has no files, or a missing build id.
func (m *Manifest) Validate() error {
	if m.BuildID == "" {
		return fmt.Errorf("manifest has no build id")
	}
	if err := m.Table.Validate(); err != nil {
		return err
	}
	for _, id := range m.Shards() {
		files, ok := m.Corpora[id]
		if !ok || len(files.Files) == 0 {
			return fmt.Errorf("shard %s is in the table but has no files", id)
		}
	}
	if m.ShortPrefix == "" {
		return fmt.Errorf("manifest has no short-prefix table")
	}
	return nil
}

// ShardFiles returns the paths of id's popularity files, resolved
// against the manifest's directory. A shard the table does not name is
// an error, so a process started with the wrong shard id fails before
// it loads anything.
func (m *Manifest) ShardFiles(id ID) ([]string, error) {
	if len(m.RangesOf(id)) == 0 {
		return nil, fmt.Errorf("shard %s: not in table version %d", id, m.Version)
	}
	files := m.Corpora[id].Files
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = filepath.Join(m.dir, f)
	}
	return paths, nil
}

// ShortPrefixPath returns the short-prefix table's path, resolved
// against the manifest's directory.
func (m *Manifest) ShortPrefixPath() string {
	return filepath.Join(m.dir, m.ShortPrefix)
}

// ReadManifest decodes and validates the manifest at path. Relative
// paths inside it resolve against path's directory.
func ReadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	m.dir = filepath.Dir(path)
	return &m, nil
}
