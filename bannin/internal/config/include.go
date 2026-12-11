package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// Included files: the main config lists glob patterns in `include`; every
// matching file may hold only `clients` and `allowed_sources`, which are
// appended to the lists of the main file (files in lexical order of their
// paths). Validation runs on the merged result, so a cluster or a key taken
// in one file is refused in another. A pattern that matches nothing is fine
// (an empty clients.d); a file that cannot be read or parsed is a config
// error, like a broken main file.

// ClientsDir is the directory (next to the main config) where
// `bannin client add` writes one file per client.
const ClientsDir = "clients.d"

// DefaultInclude is the include pattern that picks those files up.
const DefaultInclude = ClientsDir + "/*.yaml"

// Overlay replaces included files in memory (see LoadOverlay): absolute
// path → content; nil content — the file is treated as absent.
type Overlay map[string][]byte

// included is what an included file may contain.
type included struct {
	Clients []Client `yaml:"clients"`
	Sources []string `yaml:"allowed_sources"`
}

// Path returns the main config file the configuration was loaded from ("" —
// parsed from text).
func (c *Config) Path() string { return c.path }

// Files returns the included files that were read, in reading order (names
// relative to the directory of the main config when inside it).
func (c *Config) Files() []string { return c.files }

// Abs returns the absolute path of an included file by the name used in
// Files and Client.File.
func (c *Config) Abs(name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(c.dir(), name)
}

// Includes reports whether the include patterns pick up the file at path
// (whether or not it exists).
func (c *Config) Includes(path string) bool {
	path = c.Abs(path)
	for _, p := range c.patterns() {
		if ok, err := filepath.Match(p, path); err == nil && ok {
			return true
		}
	}
	return false
}

func (c *Config) dir() string {
	d := filepath.Dir(c.path)
	if abs, err := filepath.Abs(d); err == nil {
		return abs
	}
	return d
}

// patterns returns the include patterns as absolute paths.
func (c *Config) patterns() []string {
	out := make([]string, 0, len(c.Include))
	for _, p := range c.Include {
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(c.dir(), p)
		}
		out = append(out, filepath.Clean(p))
	}
	return out
}

// display is the name of an included file in messages: relative to the
// directory of the main config when inside it.
func (c *Config) display(abs string) string {
	if rel, err := filepath.Rel(c.dir(), abs); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return abs
}

// matched lists the files the include patterns match, sorted, without
// repeats. A malformed pattern is an error.
func (c *Config) matched(ov Overlay) ([]string, error) {
	for _, p := range c.Include {
		if _, err := filepath.Match(p, ""); err != nil || p == "" {
			return nil, &Error{Problems: []i18n.Message{i18n.M("config.include.pattern", "value", fmt.Sprintf("%q", p))}}
		}
	}
	set := map[string]bool{}
	for _, p := range c.patterns() {
		m, err := filepath.Glob(p)
		if err != nil {
			return nil, &Error{Cause: err}
		}
		for _, f := range m {
			set[f] = true
		}
		for f, content := range ov {
			if ok, _ := filepath.Match(p, f); ok && content != nil {
				set[f] = true
			}
		}
	}
	for f, content := range ov {
		if content == nil {
			delete(set, f)
		}
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out, nil
}

// readIncludes appends the clients and allowed_sources of the included
// files to the main lists.
func (c *Config) readIncludes(ov Overlay) error {
	files, err := c.matched(ov)
	if err != nil {
		return err
	}
	c.sourceFiles = make([]string, len(c.Sources))
	for _, f := range files {
		name := c.display(f)
		b, inMemory := ov[f]
		if !inMemory {
			if b, err = os.ReadFile(f); err != nil { // #nosec G304 G703 -- the paths come from the administrator's config
				return &Error{Cause: fmt.Errorf("%s: %w", name, err)}
			}
		}
		var inc included
		dec := yaml.NewDecoder(bytes.NewReader(b))
		dec.KnownFields(true)
		// An empty file (or only comments) adds nothing.
		if err := dec.Decode(&inc); err != nil && !errors.Is(err, io.EOF) {
			return &Error{Problems: []i18n.Message{i18n.M("config.include.invalid", "file", name)}, Cause: err}
		}
		var extra any
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return &Error{Problems: []i18n.Message{inFile(name, i18n.M("config.multiple_documents"))}}
		}
		for i := range inc.Clients {
			inc.Clients[i].file = name
		}
		c.Clients = append(c.Clients, inc.Clients...)
		c.Sources = append(c.Sources, inc.Sources...)
		for range inc.Sources {
			c.sourceFiles = append(c.sourceFiles, name)
		}
		c.files = append(c.files, name)
	}
	return nil
}

// inFile prefixes a problem with the included file it was found in; a
// problem of the main file stays as it is.
func inFile(file string, m i18n.Message) i18n.Message {
	if file == "" {
		return m
	}
	return i18n.M("config.in_file", "file", file, "problem", m)
}

// localIndex is the index of client n within its own file.
func (c *Config) localIndex(n int) int {
	i := 0
	for j := 0; j < n; j++ {
		if c.Clients[j].file == c.Clients[n].file {
			i++
		}
	}
	return i
}

// clientRef names client j in a problem of client n: "clients[0]" within
// one file, otherwise with the file of j.
func (c *Config) clientRef(n, j int) i18n.Message {
	file := c.Clients[j].file
	if file == c.Clients[n].file {
		return i18n.M("config.clients.ref", "i", c.localIndex(j))
	}
	if file == "" {
		file = filepath.Base(c.path)
	}
	return i18n.M("config.clients.ref_in", "i", c.localIndex(j), "file", file)
}

// Stamp is a fingerprint of the configuration on disk: the main file and
// every file its include patterns match (path, size, modification time). It
// changes when any of them is changed, added or removed; the service polls
// it to reload by itself. An unreadable main file gives a stamp of its own.
func Stamp(path string) string {
	var b strings.Builder
	one := func(p string) {
		st, err := os.Stat(p)
		if err != nil {
			fmt.Fprintf(&b, "%s|-\n", p)
			return
		}
		fmt.Fprintf(&b, "%s|%d:%d\n", p, st.Size(), st.ModTime().UnixNano())
	}
	one(path)
	raw, err := os.ReadFile(path) // #nosec G304 -- the config path is set by the administrator
	if err != nil {
		return b.String()
	}
	// Only the include list is needed; the rest of a (possibly broken) file
	// is not judged here.
	var v struct {
		Include []string `yaml:"include"`
	}
	if yaml.Unmarshal(raw, &v) != nil {
		return b.String()
	}
	c := &Config{Include: v.Include, path: path}
	set := map[string]bool{}
	for _, p := range c.patterns() {
		m, _ := filepath.Glob(p)
		for _, f := range m {
			set[f] = true
		}
	}
	files := make([]string, 0, len(set))
	for f := range set {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		one(f)
	}
	return b.String()
}

// ClientFile renders a file for the clients directory: one client and,
// optionally, the addresses it connects from — its own allowed_sources, so
// its key is accepted from them only.
func ClientFile(cl Client, sources []string) ([]byte, error) {
	type entry struct {
		Name     string   `yaml:"name,omitempty"`
		URI      string   `yaml:"uri,omitempty"`
		CN       string   `yaml:"cn,omitempty"`
		Pins     []string `yaml:"public_key_sha256,omitempty"`
		Clusters []string `yaml:"clusters"`
		MaxSlots int      `yaml:"max_slots,omitempty"`
		Sources  []string `yaml:"allowed_sources,omitempty"`
	}
	doc := struct {
		Clients []entry `yaml:"clients"`
	}{
		Clients: []entry{{Name: cl.Name, URI: cl.URI, CN: cl.CN, Pins: cl.PublicKeySHA256, Clusters: cl.Clusters, MaxSlots: cl.MaxSlots,
			Sources: append(append([]string(nil), cl.Sources...), sources...)}},
	}
	var buf bytes.Buffer
	buf.WriteString("# Written by `bannin client add`; replace it with `bannin client add -update`,\n# remove it with `bannin client remove`. The service applies changes by itself.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
