package prosody

import "math"

// moments accumulates the count, sum and sum of squares of a value.
type moments struct {
	n         int
	sum, sum2 float64
}

func (m *moments) add(x float64) {
	m.n++
	m.sum += x
	m.sum2 += x * x
}

func (m *moments) merge(o *moments) {
	m.n += o.n
	m.sum += o.sum
	m.sum2 += o.sum2
}

func (m *moments) mean() float64 { return m.sum / float64(m.n) }

// sd is the population standard deviation.
func (m *moments) sd() float64 {
	mu := m.mean()
	return math.Sqrt(max(0, m.sum2/float64(m.n)-mu*mu))
}

// span accumulates the speech of consecutive frames: a segment, or a Turn
// made of segments. Spans join in time order with append.
type span struct {
	// first and last are the frame indices of the first and last speech
	// frames; first is -1 while the span holds no speech.
	first, last int64
	// speechFrames counts speech frames plus gaps shorter than a pause.
	speechFrames int64
	pauses       int
	pauseFrames  int64
	nuclei       int
	pitch        moments // semitones, voiced frames
	energy       moments // dBFS, speech frames
}

func (s *span) reset() { *s = span{first: -1, last: -1} }

// speech records speech in frame idx.
func (s *span) speech(idx, minPause int64) {
	if s.first < 0 {
		s.first = idx
	} else {
		s.gap(idx-s.last-1, minPause)
	}
	s.last = idx
	s.speechFrames++
}

// gap records g silent frames between two speech frames.
func (s *span) gap(g, minPause int64) {
	switch {
	case g <= 0:
	case g >= minPause:
		s.pauses++
		s.pauseFrames += g
	default:
		s.speechFrames += g
	}
}

// append adds b, which follows s in time.
func (s *span) append(b *span, minPause int64) {
	if b.first >= 0 {
		if s.first < 0 {
			s.first = b.first
		} else {
			s.gap(b.first-s.last-1, minPause)
		}
		s.last = b.last
	}
	s.speechFrames += b.speechFrames
	s.pauses += b.pauses
	s.pauseFrames += b.pauseFrames
	s.nuclei += b.nuclei
	s.pitch.merge(&b.pitch)
	s.energy.merge(&b.energy)
}

// features fills o's raw features and extent from s.
func (s *span) features(o *Observation) {
	if s.speechFrames == 0 {
		return
	}
	o.SpeechMs = int(s.speechFrames) * frameMs
	o.VoicedMs = s.pitch.n * frameMs
	o.PauseCount = s.pauses
	if s.energy.n > 0 {
		o.set(EnergyMean, s.energy.mean())
		o.set(EnergySD, s.energy.sd())
	}
	if s.pitch.n >= minVoicedFrames {
		o.set(PitchMean, s.pitch.mean())
		o.set(PitchSD, s.pitch.sd())
	}
	if s.speechFrames >= minRateFrames {
		o.set(Rate, float64(s.nuclei)/(float64(o.SpeechMs)/1000))
	}
	o.set(PauseRatio, float64(s.pauseFrames)/float64(s.speechFrames+s.pauseFrames))
	if s.pauses > 0 {
		o.set(PauseMean, float64(s.pauseFrames)*float64(frameMs)/float64(s.pauses))
	}
}

func (o *Observation) set(f Feature, v float64) {
	o.Raw[f] = v
	o.Valid[f] = true
}
