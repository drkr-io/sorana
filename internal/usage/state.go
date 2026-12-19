package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"drkr.io/sorana/internal/provider/perr"
)

// stateVersion is the state file's format version.
const stateVersion = 1

// stateData is the state file: the current UTC day's totals, enough to
// enforce per-day budgets after a restart.
type stateData struct {
	Version   int             `json:"version"`
	Day       string          `json:"day"`
	Providers []stateProvider `json:"providers"`
	Agent     []stateModel    `json:"agent"`
	// Drafts counts the day's speculation Drafts, for per-day caps.
	Drafts *stateDrafts `json:"drafts,omitempty"`
}

type stateDrafts struct {
	Offered   uint64 `json:"offered"`
	Confirmed uint64 `json:"confirmed"`
	Discarded uint64 `json:"discarded"`
}

type stateProvider struct {
	Kind       string `json:"kind"`
	Provider   string `json:"provider"`
	Requests   uint64 `json:"requests"`
	Retries    uint64 `json:"retries"`
	AudioMs    uint64 `json:"audio_ms"`
	Characters uint64 `json:"characters"`
}

type stateModel struct {
	Model            string `json:"model"`
	InputTokens      uint64 `json:"input_tokens"`
	OutputTokens     uint64 `json:"output_tokens"`
	CacheReadTokens  uint64 `json:"cache_read_tokens"`
	CacheWriteTokens uint64 `json:"cache_write_tokens"`
}

// snapshotLocked captures the day's totals.
func (l *Ledger) snapshotLocked() stateData {
	s := stateData{Version: stateVersion, Day: l.day, Providers: []stateProvider{}, Agent: []stateModel{}}
	for _, k := range sortedKeys(l.today.prov, key.compare) {
		c := l.today.prov[k]
		s.Providers = append(s.Providers, stateProvider{
			Kind: k.kind.String(), Provider: k.name,
			Requests: c.requests, Retries: c.retries, AudioMs: ms(c.audio), Characters: c.chars,
		})
	}
	for _, m := range sortedKeys(l.today.agent, strings.Compare) {
		t := l.today.agent[m]
		s.Agent = append(s.Agent, stateModel{
			Model: m, InputTokens: t.in, OutputTokens: t.out,
			CacheReadTokens: t.cacheRead, CacheWriteTokens: t.cacheWrite,
		})
	}
	if d := l.today.drafts; *d != (drafts{}) {
		s.Drafts = &stateDrafts{Offered: d.offered, Confirmed: d.confirmed, Discarded: d.discarded}
	}
	return s
}

// snapshot captures the day's totals, rolling the day first.
func (l *Ledger) snapshot() stateData {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollLocked()
	return l.snapshotLocked()
}

// Flush writes the day's totals to the state file now. Without a state
// file it does nothing.
func (l *Ledger) Flush() error {
	if l == nil || l.state == nil {
		return nil
	}
	return l.state.write(l.snapshot())
}

// stateFile writes the day's totals in the background: each change pokes
// the writer, which writes the latest totals, so a burst of changes is
// one write and recording never waits for the disk.
type stateFile struct {
	path string
	log  *slog.Logger
	snap func() stateData

	poke chan struct{}
	stop chan struct{}
	done chan struct{}
	// wmu serialises writes.
	wmu sync.Mutex
}

func newStateFile(path string, log *slog.Logger, snap func() stateData) *stateFile {
	return &stateFile{
		path: path, log: log, snap: snap,
		poke: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// load fills u with the file's totals when they are of day. A missing
// file, or one from another day, leaves u empty.
func (f *stateFile) load(day string, u usage) error {
	b, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("usage state file: %w", err)
	}
	var s stateData
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("usage state file %s: %w", f.path, err)
	}
	if s.Version != stateVersion {
		return fmt.Errorf("usage state file %s: unknown version %d", f.path, s.Version)
	}
	if s.Day != day {
		return nil
	}
	for _, p := range s.Providers {
		k := key{name: p.Provider}
		switch p.Kind {
		case perr.ASR.String():
			k.kind = perr.ASR
		case perr.TTS.String():
			k.kind = perr.TTS
		default:
			return fmt.Errorf("usage state file %s: unknown provider kind %q", f.path, p.Kind)
		}
		c := u.counts(k)
		c.requests, c.retries, c.chars = p.Requests, p.Retries, p.Characters
		c.audio = time.Duration(p.AudioMs) * time.Millisecond
	}
	for _, m := range s.Agent {
		t := u.tokens(m.Model)
		t.in, t.out, t.cacheRead, t.cacheWrite = m.InputTokens, m.OutputTokens, m.CacheReadTokens, m.CacheWriteTokens
	}
	if d := s.Drafts; d != nil {
		*u.drafts = drafts{offered: d.Offered, confirmed: d.Confirmed, discarded: d.Discarded}
	}
	return nil
}

// start runs the writer until close.
func (f *stateFile) start() {
	go func() {
		defer close(f.done)
		for {
			select {
			case <-f.poke:
				if err := f.write(f.snap()); err != nil {
					f.log.Error("usage state file write failed", "err", err)
				}
			case <-f.stop:
				return
			}
		}
	}()
}

// save schedules a write. It never blocks.
func (f *stateFile) save() {
	select {
	case f.poke <- struct{}{}:
	default:
	}
}

// close stops the writer and writes the latest totals.
func (f *stateFile) close() error {
	close(f.stop)
	<-f.done
	return f.write(f.snap())
}

// write replaces the file atomically with s, readable by its owner only.
func (f *stateFile) write(s stateData) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f.wmu.Lock()
	defer f.wmu.Unlock()
	tmp, err := os.CreateTemp(filepath.Dir(f.path), "."+filepath.Base(f.path)+".*")
	if err != nil {
		return fmt.Errorf("usage state file: %w", err)
	}
	name := tmp.Name()
	err = tmp.Chmod(0o600)
	if err == nil {
		_, err = tmp.Write(append(b, '\n'))
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, f.path)
	}
	if err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("usage state file: %w", err)
	}
	return nil
}
