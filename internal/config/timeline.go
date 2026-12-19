package config

import (
	"fmt"
	"path/filepath"
)

// Timeline enables Session timelines: each Session's controller inputs and
// outputs, with conversation text replaced by its length and word count,
// at most 50 MB per Session, the last 20 Sessions kept.
type Timeline struct {
	// Dir holds the timelines; it is created with mode 0700.
	Dir string `yaml:"dir"`
}

func (c *Config) validateTimeline(p *problems) {
	t := c.Timeline
	switch {
	case t == nil:
	case t.Dir == "":
		p.add("timeline.dir", "required")
	case !filepath.IsAbs(t.Dir):
		p.add("timeline.dir", fmt.Sprintf("%q is not an absolute path", t.Dir))
	}
}
