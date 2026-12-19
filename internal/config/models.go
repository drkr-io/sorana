package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"drkr.io/sorana/internal/models"
)

// Models configures local inference files, fetched at daemon start from
// the manifest built into the binary.
type Models struct {
	// Enabled lists the model IDs to fetch and load. None by default.
	Enabled []string `yaml:"enabled,omitempty"`
	// CacheDir defaults to sorana/models in the user's cache directory.
	CacheDir string `yaml:"cache_dir"`
	// Offline forbids downloads at daemon start: every enabled file must
	// already be cached, for example by "sorana models fetch".
	Offline bool `yaml:"offline"`
	// AcceptLicenses maps a manifest entry ID to the SHA-256 of the
	// licence text the operator accepted. Entries whose licence needs
	// acceptance are fetched only when this matches the manifest.
	AcceptLicenses map[string]string `yaml:"accept_licenses,omitempty"`
	// ONNXRuntime selects the ONNX Runtime library.
	ONNXRuntime ONNXRuntime `yaml:"onnxruntime"`
}

// ONNXRuntime selects the ONNX Runtime library ONNX models run on.
type ONNXRuntime struct {
	// Library is the path of a system ONNX Runtime library; its API
	// version is checked at start. Unset, the pinned official build is
	// fetched when an enabled model needs it.
	Library string `yaml:"library,omitempty"`
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (c *Config) applyModelDefaults() {
	if c.Models.CacheDir == "" {
		if d, err := os.UserCacheDir(); err == nil {
			c.Models.CacheDir = filepath.Join(d, "sorana", "models")
		}
	}
}

func (c *Config) validateModels(p *problems) {
	m, man := c.Models, models.Embedded()
	switch {
	case m.CacheDir == "" && len(m.Enabled) > 0:
		p.add("models.cache_dir", "not set, and no user cache directory to default to")
	case m.CacheDir != "" && !filepath.IsAbs(m.CacheDir):
		p.add("models.cache_dir", fmt.Sprintf("%q is not an absolute path", m.CacheDir))
	}
	for i, id := range m.Enabled {
		path := fmt.Sprintf("models.enabled[%d]", i)
		switch {
		case man.Model(id) == nil:
			p.add(path, fmt.Sprintf("unknown model %q; one of %s", id, strings.Join(man.ModelIDs(), ", ")))
		case slices.Contains(m.Enabled[:i], id):
			p.add(path, fmt.Sprintf("duplicate model %q", id))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(m.AcceptLicenses)) {
		path := "models.accept_licenses." + id
		if man.Model(id) == nil && man.RuntimeEntry(id) == nil {
			p.add(path, fmt.Sprintf("unknown manifest entry %q", id))
		}
		if !sha256Hex.MatchString(m.AcceptLicenses[id]) {
			p.add(path, "not a lowercase hex SHA-256 of the licence text")
		}
	}
	if l := m.ONNXRuntime.Library; l != "" && !filepath.IsAbs(l) {
		p.add("models.onnxruntime.library", fmt.Sprintf("%q is not an absolute path", l))
	}
}
