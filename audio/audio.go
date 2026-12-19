// Package audio defines the PCM frame type and conventions shared by the
// engine and its providers and transports: mono int16 in 20 ms frames,
// 16 kHz inbound and 48 kHz outbound.
package audio

import "time"

const (
	// FrameDuration is the length of one frame.
	FrameDuration = 20 * time.Millisecond
	// InRate is the sample rate of inbound (Participant) audio.
	InRate = 16000
	// OutRate is the sample rate of published audio; it matches the Opus
	// RTP clock.
	OutRate = 48000
	// InFrameSamples is the number of samples in one inbound frame.
	InFrameSamples = InRate / 1000 * 20
	// OutFrameSamples is the number of samples in one outbound frame.
	OutFrameSamples = OutRate / 1000 * 20
)

// Frame is one 20 ms frame of mono int16 PCM. Receivers must not retain it
// beyond the call that hands it over; copy what you keep.
type Frame []int16
