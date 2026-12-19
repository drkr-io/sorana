// Package models acquires local inference files: model weights and the
// ONNX Runtime shared library. An embedded manifest pins every file by
// URL and SHA-256. Files are fetched into a cache directory at daemon
// start, never during a call, and verified on every start.
package models

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Platform keys an Artifact usable on every platform.
const AnyPlatform = "any"

// ArchiveTarGz is the only archive format a manifest may name.
const ArchiveTarGz = "tar.gz"

// Manifest lists the models and runtimes Sorana can fetch.
type Manifest struct {
	Models   []Entry `json:"models"`
	Runtimes []Entry `json:"runtimes"`
}

// Entry is one model or runtime.
type Entry struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	// Runtime names the runtime entry a model needs; models only.
	Runtime string `json:"runtime,omitempty"`
	// Version is a runtime's release version; runtimes only.
	Version string `json:"version,omitempty"`
	// APIVersion is the ORT C API version Sorana requests; a system
	// library must support it. Runtimes only.
	APIVersion uint32  `json:"api_version,omitempty"`
	License    License `json:"license"`
	// Platforms maps "GOOS/GOARCH", or AnyPlatform, to the file to fetch.
	Platforms map[string]Artifact `json:"platforms"`
}

// License is an entry's licence. Its text is fetched and verified like
// any artefact.
type License struct {
	// SPDX is an SPDX licence ID or a LicenseRef.
	SPDX string `json:"spdx"`
	// URL serves the licence text, pinned to a commit.
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	// Acceptance requires the operator to accept the licence in config
	// by its SHA256 before the entry is fetched.
	Acceptance bool `json:"acceptance,omitempty"`
}

// Artifact is one downloadable file. A plain file is the entry's file;
// an archive yields its Members, the first being the entry's file.
type Artifact struct {
	URL     string   `json:"url"`
	SHA256  string   `json:"sha256"`
	Size    int64    `json:"size"`
	Archive string   `json:"archive,omitempty"`
	Members []Member `json:"members,omitempty"`
}

// Member is a regular file extracted from an archive.
type Member struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// file is one cached file of an Artifact.
type file struct {
	name   string
	sha256 string
}

// files returns the cached files of a, the entry's file first.
func (a Artifact) files() []file {
	if a.Archive == "" {
		return []file{{path.Base(urlPath(a.URL)), a.SHA256}}
	}
	out := make([]file, len(a.Members))
	for i, m := range a.Members {
		out[i] = file{path.Base(m.Path), m.SHA256}
	}
	return out
}

func urlPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Path
}

//go:embed manifest.json
var embedded []byte

// Embedded returns the manifest built into this binary.
var Embedded = sync.OnceValue(func() *Manifest {
	m, err := ParseManifest(embedded)
	if err != nil {
		panic("models: embedded manifest: " + err.Error())
	}
	return m
})

// ParseManifest decodes and validates a JSON manifest. Unknown fields
// are errors.
func ParseManifest(b []byte) (*Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Model returns the model with id, or nil.
func (m *Manifest) Model(id string) *Entry { return find(m.Models, id) }

// RuntimeEntry returns the runtime with id, or nil.
func (m *Manifest) RuntimeEntry(id string) *Entry { return find(m.Runtimes, id) }

// ModelIDs returns every model ID in manifest order.
func (m *Manifest) ModelIDs() []string {
	ids := make([]string, len(m.Models))
	for i, e := range m.Models {
		ids[i] = e.ID
	}
	return ids
}

func find(es []Entry, id string) *Entry {
	for i := range es {
		if es[i].ID == id {
			return &es[i]
		}
	}
	return nil
}

var (
	sha256Hex  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	commitHex  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	entryID    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)
	platformRE = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+$`)
)

// Validate reports every problem in m.
func (m *Manifest) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	ids := map[string]bool{}
	check := func(e Entry, model bool) {
		if !entryID.MatchString(e.ID) {
			bad("entry id %q: want lowercase letters, digits, '.' and '-'", e.ID)
		}
		if ids[e.ID] {
			bad("%s: duplicate id", e.ID)
		}
		ids[e.ID] = true
		if model {
			if m.RuntimeEntry(e.Runtime) == nil {
				bad("%s: unknown runtime %q", e.ID, e.Runtime)
			}
		} else if e.APIVersion == 0 || e.Version == "" {
			bad("%s: a runtime needs version and api_version", e.ID)
		}
		l := e.License
		if l.SPDX == "" {
			bad("%s: license.spdx is empty", e.ID)
		}
		if !pinned(l.URL) {
			bad("%s: license.url %q is not an https URL pinned to a commit", e.ID, l.URL)
		}
		if !sha256Hex.MatchString(l.SHA256) {
			bad("%s: license.sha256 %q is not a SHA-256", e.ID, l.SHA256)
		}
		if len(e.Platforms) == 0 {
			bad("%s: no platforms", e.ID)
		}
		for p, a := range e.Platforms {
			if err := a.validate(model); err != nil {
				bad("%s %s: %w", e.ID, p, err)
			}
			if p != AnyPlatform && !platformRE.MatchString(p) {
				bad("%s: platform %q is not %q or GOOS/GOARCH", e.ID, p, AnyPlatform)
			}
		}
	}
	for _, e := range m.Runtimes {
		check(e, false)
	}
	for _, e := range m.Models {
		check(e, true)
	}
	return errors.Join(errs...)
}

func (a Artifact) validate(model bool) error {
	switch {
	case model && !pinned(a.URL):
		return fmt.Errorf("url %q is not an https URL pinned to a commit", a.URL)
	case !strings.HasPrefix(a.URL, "https://"):
		return fmt.Errorf("url %q is not an https URL", a.URL)
	case !sha256Hex.MatchString(a.SHA256):
		return fmt.Errorf("sha256 %q is not a SHA-256", a.SHA256)
	case a.Size <= 0:
		return errors.New("size must be positive")
	case a.Archive == "" && len(a.Members) > 0:
		return errors.New("members need an archive")
	case a.Archive == "" && strings.Trim(path.Base(urlPath(a.URL)), "./") == "":
		return fmt.Errorf("url %q names no file", a.URL)
	case a.Archive != "" && a.Archive != ArchiveTarGz:
		return fmt.Errorf("archive %q is not %q", a.Archive, ArchiveTarGz)
	case a.Archive != "" && len(a.Members) == 0:
		return errors.New("an archive needs members")
	}
	var names []string
	for _, m := range a.Members {
		if !fs.ValidPath(m.Path) || m.Path == "." {
			return fmt.Errorf("member path %q is not a clean relative path", m.Path)
		}
		if !sha256Hex.MatchString(m.SHA256) {
			return fmt.Errorf("member %s: sha256 %q is not a SHA-256", m.Path, m.SHA256)
		}
		name := path.Base(m.Path)
		if slices.Contains(names, name) {
			return fmt.Errorf("member %s: duplicate file name %q", m.Path, name)
		}
		names = append(names, name)
	}
	return nil
}

// pinned reports whether raw is an https URL with a 40-hex commit as one
// of its path segments.
func pinned(raw string) bool {
	return strings.HasPrefix(raw, "https://") &&
		slices.ContainsFunc(strings.Split(urlPath(raw), "/"), commitHex.MatchString)
}
