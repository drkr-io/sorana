package daemon

import (
	"context"
	"crypto/x509"
	"sync"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/matrix"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/transport/livekit"
)

// NewWithFakes is New with scripted fake ASR transcripts and the inbound
// 16 kHz audio of fake:// transports.
func NewWithFakes(cfg *config.Config, opts Options, asr []string, pcm []int16) (*Daemon, error) {
	return newDaemon(cfg, opts, fakeInput{asr: asr, pcm: pcm})
}

// LoseMedia makes the fake:// transport of Session id lose its call with
// err; false if the Session has none.
func LoseMedia(d *Daemon, id string, err error) bool {
	tp, ok := d.media.get(id).(*fake.Transport)
	if ok {
		tp.Lose(err)
	}
	return ok
}

// FakeMatrixMedia makes the daemon's Matrix calls run on fake transports
// instead of dialling their SFUs, and trusts roots for foci; attached
// receives each call's endpoints. The caller is reported as a participant
// once the transport starts. Call it before the daemon serves.
func FakeMatrixMedia(d *Daemon, roots *x509.CertPool, attached func([]livekit.Endpoint)) error {
	a, err := matrix.New(matrix.Options{Config: d.cfg.Matrix, Host: d.matrix, Clock: d.clk, Log: d.log, FociRootCAs: roots})
	if err != nil {
		return err
	}
	d.matrix.adapter = a
	d.matrix.media = func(at matrix.Attach, onEvent func(livekit.Event)) (callMedia, error) {
		attached(at.Endpoints)
		return &fakeMedia{Transport: fake.NewTransport(d.clk, d.fakePCM), onEvent: onEvent, done: make(chan struct{})}, nil
	}
	return nil
}

// fakeMedia is a keyless fake call transport whose only remote
// participant is "caller".
type fakeMedia struct {
	*fake.Transport
	onEvent func(livekit.Event)
	once    sync.Once
	done    chan struct{}
}

func (m *fakeMedia) Start(ctx context.Context, onFrame func(audio.Frame)) error {
	if err := m.Transport.Start(ctx, onFrame); err != nil {
		return err
	}
	m.onEvent(livekit.Event{Kind: livekit.ParticipantJoined, Identity: "caller"})
	context.AfterFunc(ctx, func() { _ = m.Close() })
	return nil
}

func (m *fakeMedia) Done() <-chan struct{} { return m.done }
func (m *fakeMedia) Err() error            { return nil }
func (m *fakeMedia) Close() error {
	m.once.Do(func() { close(m.done) })
	return nil
}
func (m *fakeMedia) InstallLocalKey(uint32, []byte) error      { return nil }
func (m *fakeMedia) ActivateLocalKey(uint32) error             { return nil }
func (m *fakeMedia) SetRemoteKey(string, uint32, []byte) error { return nil }
func (m *fakeMedia) ForgetParticipant(string)                  {}
