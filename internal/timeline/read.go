package timeline

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// Timeline is a decoded timeline.
type Timeline struct {
	Header Header
	Events []Event
	// Truncated: the recording hit its size cap.
	Truncated bool
}

// ReadFile decodes the timeline at path.
func ReadFile(path string) (*Timeline, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return Read(f)
}

// Read decodes a timeline.
func Read(r io.Reader) (*Timeline, error) {
	dec := json.NewDecoder(bufio.NewReader(r))
	var tl Timeline
	if err := dec.Decode(&tl.Header); err != nil {
		return nil, fmt.Errorf("timeline: header: %w", err)
	}
	if tl.Header.V != Version {
		return nil, fmt.Errorf("timeline: unsupported version %d", tl.Header.V)
	}
	for {
		var e Event
		err := dec.Decode(&e)
		if errors.Is(err, io.EOF) {
			return &tl, nil
		}
		if err != nil {
			return nil, fmt.Errorf("timeline: event %d: %w", len(tl.Events), err)
		}
		if e.Kind == KindTruncated {
			tl.Truncated = true
		}
		tl.Events = append(tl.Events, e)
	}
}
