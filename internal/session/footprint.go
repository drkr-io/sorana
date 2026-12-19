package session

// Footprint is what a Session holds in memory that could grow with the
// length of a call: inbox capacity, the conversation state the controller
// keeps, and the audio buffers. A long call stays bounded when these stop
// growing.
type Footprint struct {
	// Inboxes is the capacity of the controller's, listener's and
	// speaker's inboxes, in events.
	Inboxes int
	// Ledger is the Heard ledger's length, at most ledgerSize.
	Ledger int
	// Responses counts the Responses the controller holds: pending,
	// active and awaiting a Delivery report.
	Responses int
	// Segments counts the open Turn's segments.
	Segments int
	// Observing counts committed revisions awaiting their
	// acoustic.observation; Cues counts queued Reactions.
	Observing, Cues int
	// TurnAudio is the capacity of the listener's Turn audio window and
	// Stops its unclaimed VAD stops, in samples and marks.
	TurnAudio, Stops int
	// Queue is the capacity of the speaker's frame queue.
	Queue int
}

// Footprint reports the Session's Footprint. It reads state owned by the
// Session's goroutines, so it may run only while every one of them is idle,
// as replay's clock callbacks do; it exists for bounds tests.
func (s *Session) Footprint() Footprint {
	c := s.ctl
	f := Footprint{
		Inboxes:   c.in.Cap() + c.lis.in.Cap() + c.spk.in.Cap(),
		Ledger:    len(c.ledger.entries),
		Responses: len(c.responses) + len(c.flushing),
		Observing: len(c.observing),
		Cues:      len(c.lane),
		TurnAudio: cap(c.lis.turnPCM),
		Stops:     len(c.lis.stops),
		Queue:     cap(c.spk.qbuf),
	}
	if c.turn != nil {
		f.Segments = len(c.turn.segments)
	}
	return f
}
