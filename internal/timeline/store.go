package timeline

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/policy"
)

// Defaults for Options.
const (
	// DefaultMaxBytes caps one Session's timeline at 50 MB.
	DefaultMaxBytes = 50 << 20
	// DefaultKeep keeps the timelines of the last 20 Sessions.
	DefaultKeep = 20
)

// Ext is the timeline file extension.
const Ext = ".timeline.jsonl"

// Options configures a Store.
type Options struct {
	// Dir holds the timelines. It is created, or narrowed, to mode 0700.
	Dir string
	// MaxBytes caps each timeline; DefaultMaxBytes when zero.
	MaxBytes int64
	// Keep is how many timelines are kept; DefaultKeep when zero.
	Keep int
	// OnError reports failures to create, write or prune timelines; a
	// failure never affects the Session.
	OnError func(error)
}

// Store creates one timeline per Session in a directory and keeps the
// newest Keep of them.
type Store struct {
	opts Options
	// mu serializes creating and pruning files and guards live.
	mu  sync.Mutex
	seq int
	// live maps a recording Session's ID to its Recorder, for Meter.
	live map[string]*Recorder
}

// NewStore prepares opts.Dir.
func NewStore(opts Options) (*Store, error) {
	if opts.Dir == "" {
		return nil, errors.New("timeline: no directory")
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = DefaultMaxBytes
	}
	if opts.Keep <= 0 {
		opts.Keep = DefaultKeep
	}
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("timeline: %w", err)
	}
	if err := os.Chmod(opts.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("timeline: %w", err)
	}
	return &Store{opts: opts}, nil
}

// Dir returns the timeline directory.
func (s *Store) Dir() string { return s.opts.Dir }

// Open starts a timeline for a Session on clk, the Session's Clock, and
// prunes the oldest beyond Keep. On a nil Store, or when the file cannot
// be created (reported to OnError), it returns nil, which records
// nothing.
func (s *Store) Open(clk clock.Clock, session, participant, language string) *Recorder {
	if s == nil {
		return nil
	}
	now := clk.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	// The sequence number orders Sessions started at the same instant.
	name := fmt.Sprintf("%s-%08d-%s%s", now.UTC().Format("20060102T150405.000000000Z"), s.seq, safeName(session), Ext)
	s.seq++
	f, err := os.OpenFile(filepath.Join(s.opts.Dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		s.report(fmt.Errorf("timeline: %w", err))
		return nil
	}
	s.prune()
	h := Header{V: Version, Session: session, Participant: participant, Language: language, Start: now}
	r := newRecorder(f, clk, h, s.opts.MaxBytes, s.opts.OnError)
	if s.live == nil {
		s.live = map[string]*Recorder{}
	}
	s.live[session] = r
	r.unregister = func() {
		s.mu.Lock()
		if s.live[session] == r {
			delete(s.live, session)
		}
		s.mu.Unlock()
	}
	return r
}

// Meter wraps next, the reliability policy's Meter, so the provider
// requests of each recording Session are recorded in its timeline. On a
// nil Store it returns next.
func (s *Store) Meter(next policy.Meter) policy.Meter {
	if s == nil {
		return next
	}
	return storeMeter{s, next}
}

type storeMeter struct {
	s    *Store
	next policy.Meter
}

func (m storeMeter) Record(session string, e policy.Event) {
	m.s.mu.Lock()
	r := m.s.live[session]
	m.s.mu.Unlock()
	if r != nil {
		r.meter(e)
	}
	m.next.Record(session, e)
}

func (m storeMeter) Spent(session string, kind perr.Kind, provider string) bool {
	return m.next.Spent(session, kind, provider)
}

// prune removes the oldest timelines beyond Keep. Names start with the
// creation time, so name order is age order. s.mu is held.
func (s *Store) prune() {
	ents, err := os.ReadDir(s.opts.Dir)
	if err != nil {
		s.report(fmt.Errorf("timeline: %w", err))
		return
	}
	var names []string
	for _, e := range ents {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), Ext) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	for _, n := range names[:max(len(names)-s.opts.Keep, 0)] {
		if err := os.Remove(filepath.Join(s.opts.Dir, n)); err != nil {
			s.report(fmt.Errorf("timeline: %w", err))
		}
	}
}

func (s *Store) report(err error) {
	if s.opts.OnError != nil {
		s.opts.OnError(err)
	}
}

// safeName keeps a Session ID usable in a file name.
func safeName(id string) string {
	b := []byte(id)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			b[i] = '_'
		}
	}
	if len(b) > 64 {
		b = b[:64]
	}
	return string(b)
}
