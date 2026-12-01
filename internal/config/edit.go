package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// ErrConfigChanged is returned by UpdateRepos when the file no longer matches
// the hash the caller loaded it with: someone else edited it in between.
var ErrConfigChanged = errors.New("the config file changed since it was loaded")

// editMu serialises UpdateRepos calls within this process. Writers in other
// processes (the CLI, an editor) are caught by the hash check instead.
var editMu sync.Mutex

// FileHash returns the SHA-256 of the config file at path, the token
// UpdateRepos uses to detect concurrent edits.
func FileHash(path string) (string, error) {
	data, err := os.ReadFile(ExpandPath(path))
	if err != nil {
		return "", err
	}
	return hashBytes(data), nil
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// UpdateRepos applies edit to the configured repos and writes the result back,
// unlike Save:
//
//   - It refuses with ErrConfigChanged if the file's hash isn't expectHash.
//   - It validates the whole config before writing.
//   - It edits the YAML document in place, so comments, key order and the
//     content of every repo entry the edit didn't change are kept. The file is
//     re-encoded with 4-space indentation (what Save writes), so a hand-written
//     file indented differently is re-indented, and an edited repo is written
//     out with all its fields.
//   - It keeps the previous file as config.yaml.bak-web (see UpdateReposAs)
//     and replaces the file atomically (temp file + rename), with mode 0600.
//
// It returns the new file's hash.
func UpdateRepos(path, expectHash string, edit func([]RepoConfig) ([]RepoConfig, error)) (string, error) {
	return UpdateReposAs(path, expectHash, "web", edit)
}

// UpdateReposAs is UpdateRepos for a named caller: the previous file is kept
// as config.yaml.bak-<who> ("web" for the dashboard, "cli" for promote and
// demote), so one caller's edit doesn't overwrite the other's backup.
func UpdateReposAs(path, expectHash, who string, edit func([]RepoConfig) ([]RepoConfig, error)) (string, error) {
	if who == "" || strings.ContainsAny(who, `/\.`) {
		return "", fmt.Errorf("invalid backup name %q", who)
	}
	editMu.Lock()
	defer editMu.Unlock()

	path = ExpandPath(path)
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading config file: %w", err)
	}
	if hashBytes(data) != expectHash {
		return "", ErrConfigChanged
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("parsing config file: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return "", errors.New("config file is not a YAML mapping")
	}
	cfg := DefaultConfig()
	if err := doc.Decode(&cfg); err != nil {
		return "", fmt.Errorf("decoding config file: %w", err)
	}

	old := append([]RepoConfig(nil), cfg.Repos...)
	repos, err := edit(append([]RepoConfig(nil), cfg.Repos...))
	if err != nil {
		return "", err
	}
	cfg.Repos = repos
	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("invalid config: %w", err)
	}

	if err := setReposNode(doc.Content[0], old, repos); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(4) // the indentation Save writes
	if err := enc.Encode(&doc); err != nil {
		return "", fmt.Errorf("encoding config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", fmt.Errorf("encoding config: %w", err)
	}
	out := buf.Bytes()

	if err := writeFileAtomic(path+".bak-"+who, data); err != nil {
		return "", fmt.Errorf("writing backup: %w", err)
	}
	if err := writeFileAtomic(path, out); err != nil {
		return "", err
	}
	return hashBytes(out), nil
}

// setReposNode replaces the repos sequence in the root mapping, reusing the
// original node of every repo that is unchanged so its comments survive.
func setReposNode(root *yaml.Node, old, repos []RepoConfig) error {
	var seq *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "repos" {
			seq = root.Content[i+1]
			break
		}
	}
	if seq == nil {
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "repos"}, seq)
	}
	if seq.Kind != yaml.SequenceNode {
		seq.Kind, seq.Tag, seq.Value, seq.Style, seq.Content = yaml.SequenceNode, "!!seq", "", 0, nil
	}

	// Original nodes by repo name, only when they decode to what was loaded.
	byName := map[string]*yaml.Node{}
	for i, n := range seq.Content {
		if i < len(old) {
			byName[old[i].Name] = n
		}
	}
	oldByName := map[string]RepoConfig{}
	for _, r := range old {
		oldByName[r.Name] = r
	}

	content := make([]*yaml.Node, 0, len(repos))
	for _, r := range repos {
		if n, ok := byName[r.Name]; ok && reflect.DeepEqual(oldByName[r.Name], r) {
			content = append(content, n)
			continue
		}
		var n yaml.Node
		if err := n.Encode(r); err != nil {
			return fmt.Errorf("encoding repo %s: %w", r.Name, err)
		}
		content = append(content, &n)
	}
	seq.Content = content
	seq.Style = 0 // block style
	return nil
}

// writeFileAtomic writes data to a temp file next to path and renames it
// into place, so a crash never leaves a half-written file. Mode is 0600.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("restricting temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("syncing temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replacing %s: %w", path, err)
	}
	return nil
}
