package config

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// ReactionBands are the intensity bands of a Reaction variant.
var ReactionBands = []string{"low", "mid", "high"}

// Notice kinds, configured as Reaction kinds with these IDs.
const (
	NoticeGreeting = "notice.greeting"
	NoticeSorry    = "notice.sorry"
)

// Reactions configures Reaction and local-notice assets.
type Reactions struct {
	// CacheDir holds synthesised assets; it defaults to the user cache
	// directory.
	CacheDir string `yaml:"cache_dir,omitempty"`
	// Kinds lists the Reaction kinds and the notices ("notice.greeting",
	// "notice.sorry", "notice.reconnecting", "notice.goodbye").
	Kinds   []ReactionKind `yaml:"kinds,omitempty"`
	Notices Notices        `yaml:"notices"`
}

// ReactionKind is a Reaction kind and its assets.
type ReactionKind struct {
	ID       string            `yaml:"id"`
	Variants []ReactionVariant `yaml:"variants"`
}

// ReactionVariant is one asset of a kind: a WAV file, or text synthesised
// once by the configured TTS and cached, falling back to the file.
type ReactionVariant struct {
	// Language is a BCP 47 tag; empty suits every language.
	Language string `yaml:"language,omitempty"`
	// Voice limits a variant to one TTS voice; empty suits every voice.
	Voice string `yaml:"voice,omitempty"`
	// Band is low, mid or high; it defaults to mid.
	Band string `yaml:"band,omitempty"`
	// File is an absolute path to a 16-bit mono WAV at 16, 24 or 48 kHz.
	File string `yaml:"file,omitempty"`
	Text string `yaml:"text,omitempty"`
}

// Notices enables the optional local notices.
type Notices struct {
	// Greeting plays the AI-disclosure greeting as each Session starts.
	Greeting bool `yaml:"greeting"`
	// Sorry plays a notice when a Response fails.
	Sorry bool `yaml:"sorry"`
}

// Acoustic configures acoustic observations sent to the Agent.
type Acoustic struct {
	// Prosody sends prosody features with each committed Turn.
	Prosody bool `yaml:"prosody"`
}

func (c *Config) validateReactions(p *problems) {
	r := c.Reactions
	if r.CacheDir != "" && !filepath.IsAbs(r.CacheDir) {
		p.add("reactions.cache_dir", fmt.Sprintf("%q is not an absolute path", r.CacheDir))
	}
	var ids []string
	for i, k := range r.Kinds {
		path := fmt.Sprintf("reactions.kinds[%d]", i)
		switch {
		case k.ID == "":
			p.add(path+".id", "required")
		case slices.Contains(ids, k.ID):
			p.add(path+".id", fmt.Sprintf("duplicate kind %q", k.ID))
		case strings.HasPrefix(k.ID, "notice.") && !slices.Contains(noticeKinds, k.ID):
			p.add(path+".id", fmt.Sprintf("unknown notice %q", k.ID))
		}
		ids = append(ids, k.ID)
		if len(k.Variants) == 0 {
			p.add(path+".variants", "at least one variant is required")
		}
		for j, v := range k.Variants {
			vp := fmt.Sprintf("%s.variants[%d]", path, j)
			if v.Band != "" && !slices.Contains(ReactionBands, v.Band) {
				p.add(vp+".band", fmt.Sprintf("unknown band %q; use low, mid or high", v.Band))
			}
			switch {
			case v.File == "" && v.Text == "":
				p.add(vp, "set file, text or both")
			case v.File != "" && !filepath.IsAbs(v.File):
				p.add(vp+".file", fmt.Sprintf("%q is not an absolute path", v.File))
			}
		}
	}
	if r.Notices.Greeting && !slices.Contains(ids, NoticeGreeting) {
		p.add("reactions.notices.greeting", "set, but no "+NoticeGreeting+" kind is configured")
	}
	if r.Notices.Sorry && !slices.Contains(ids, NoticeSorry) {
		p.add("reactions.notices.sorry", "set, but no "+NoticeSorry+" kind is configured")
	}
}

var noticeKinds = []string{NoticeGreeting, NoticeSorry, "notice.reconnecting", "notice.goodbye"}
