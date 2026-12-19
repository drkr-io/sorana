//go:build livekit

// The live test joins local LiveKit dev servers. It needs livekit-server on
// PATH and runs with:
//
//	go test -tags livekit -run TestLive ./internal/transport/livekit
package livekit

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/server-sdk-go/v2/e2ee"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/dsp"
)

const (
	liveKey    = "devkey"
	liveSecret = "sorana-live-test-secret-0123456789abcdef"
	liveRoom   = "sorana-live"
)

func freePort(t *testing.T, network string) int {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		return c.LocalAddr().(*net.UDPAddr).Port
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// startSFU runs one livekit-server --dev and returns its URL.
func startSFU(t *testing.T, bin string) string {
	t.Helper()
	port := freePort(t, "tcp")
	body := fmt.Sprintf("port: %d\nbind_addresses: [127.0.0.1]\nrtc:\n  tcp_port: %d\n  udp_port: %d\n  use_external_ip: false\nkeys:\n  %s: %s\n",
		port, freePort(t, "tcp"), freePort(t, "udp"), liveKey, liveSecret)
	cmd := exec.Command(bin, "--dev", "--node-ip", "127.0.0.1", "--config-body", body)
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() && os.Getenv("SORANA_LIVEKIT_LOGS") != "" {
			t.Logf("livekit-server on %d:\n%s", port, logs.String())
		}
	})
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	for deadline := time.Now().Add(15 * time.Second); ; {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			return "ws://" + addr
		}
		if time.Now().After(deadline) {
			t.Fatalf("livekit-server did not start:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func liveToken(t *testing.T, identity string) string {
	t.Helper()
	at := auth.NewAccessToken(liveKey, liveSecret)
	at.SetVideoGrant(&auth.VideoGrant{RoomJoin: true, Room: liveRoom}).SetIdentity(identity).SetValidFor(time.Hour)
	tok, err := at.ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// listener collects one remote track's decrypted audio.
type listener struct {
	mu     sync.Mutex
	pcm    []int16
	kids   map[byte]int
	failed int
}

func (l *listener) window() (pcm []int16, kids map[byte]int, failed int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	pcm, kids, failed = l.pcm, l.kids, l.failed
	l.pcm, l.kids, l.failed = nil, map[byte]int{}, 0
	return
}

// listen reads a track; ring nil means a keyless eavesdropper, which
// treats wire frames as plain Opus.
func (l *listener) listen(track *webrtc.TrackRemote, ring *keyring) {
	l.mu.Lock()
	l.kids = map[byte]int{}
	l.mu.Unlock()
	dec, _ := dsp.NewDecoder(audio.InRate)
	var fd interface{ DecryptFrame([]byte) ([]byte, error) } = plainFrames{}
	if ring != nil {
		fd, _ = lksdk.NewFrameDecryptor(ring, lksdk.CodecOpus, nil)
	}
	td := e2ee.NewTrackDecryptor(track, frameFunc(func(p []byte) ([]byte, error) {
		if len(p) > 0 {
			l.mu.Lock()
			l.kids[p[len(p)-1]]++
			l.mu.Unlock()
		}
		out, err := fd.DecryptFrame(p)
		if err != nil {
			l.mu.Lock()
			l.failed++
			l.mu.Unlock()
			return nil, nil
		}
		return out, nil
	}))
	for {
		s, err := td.ReadSample()
		if err != nil {
			return
		}
		pcm, err := dec.Decode(s.Data)
		if err != nil {
			continue
		}
		l.mu.Lock()
		l.pcm = append(l.pcm, pcm...)
		l.mu.Unlock()
	}
}

type frameFunc func([]byte) ([]byte, error)

func (f frameFunc) DecryptFrame(p []byte) ([]byte, error) { return f(p) }

// sine fills 20 ms frames of a tone.
type sine struct {
	hz, phase float64
}

func (s *sine) frame(rate int) audio.Frame {
	f := make(audio.Frame, rate/50)
	for i := range f {
		f[i] = int16(0.3 * math.MaxInt16 * math.Sin(s.phase))
		s.phase += 2 * math.Pi * s.hz / float64(rate)
	}
	return f
}

func pace(ctx context.Context, send func()) {
	tick := time.NewTicker(audio.FrameDuration)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			send()
		}
	}
}

func wantHearing(t *testing.T, what string, pcm []int16, hz float64) {
	t.Helper()
	db, frac := toneOf(pcm, hz, audio.InRate)
	t.Logf("%s: %d samples, %.1f dBFS, %.3f at %v Hz", what, len(pcm), db, frac, hz)
	if len(pcm) < audio.InRate/2 || db < -25 || frac < 0.8 {
		t.Errorf("%s: want at least 0.5 s of a loud %v Hz tone", what, hz)
	}
}

// TestLive: Sorana publishes on SFU A and subscribes on SFU B, plus a
// second subscribe endpoint on A that must merge with the publish one. A
// peer configured like Element Call publishes on B and listens on A. Both
// directions carry encrypted audio through a rotation each, a keyless
// eavesdropper hears noise, and a duplicate-identity kick ends the
// transport.
func TestLive(t *testing.T) {
	bin, err := exec.LookPath("livekit-server")
	if err != nil {
		t.Skip("livekit-server is not on PATH")
	}
	sfuA, sfuB := startSFU(t, bin), startSFU(t, bin)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	sorana0, sorana1 := secret(0x53), secret(0x54)
	peer0, peer1 := secret(0x4a), secret(0x4b)

	// The peer: its own key ring, and Sorana's keys to hear it.
	peerRing, soranaRing := &keyring{}, &keyring{}
	for _, k := range []struct {
		r *keyring
		i uint32
		s []byte
	}{{peerRing, 0, peer0}, {soranaRing, 0, sorana0}} {
		d, _ := deriveKey(k.s)
		k.r.install(k.i, d)
	}
	_ = peerRing.activate(0)
	heard := &listener{}
	peerSub, err := lksdk.ConnectToRoomWithToken(sfuA, liveToken(t, "peer"), &lksdk.RoomCallback{
		ParticipantCallback: lksdk.ParticipantCallback{
			OnTrackSubscribed: func(tr *webrtc.TrackRemote, _ *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
				if rp.Identity() == "sorana" {
					go heard.listen(tr, soranaRing)
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer peerSub.Disconnect()
	peerPub, err := lksdk.ConnectToRoomWithToken(sfuB, liveToken(t, "peer"), &lksdk.RoomCallback{}, lksdk.WithAutoSubscribe(false))
	if err != nil {
		t.Fatal(err)
	}
	defer peerPub.Disconnect()
	peerTrack, err := lksdk.NewLocalSampleTrack(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2},
		lksdk.WithFrameEncryptor(&frameEncryptor{ring: peerRing}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peerPub.LocalParticipant.PublishTrack(peerTrack, &lksdk.TrackPublicationOptions{
		Name: "peer", Source: livekit.TrackSource_MICROPHONE, Encryption: livekit.Encryption_GCM,
	}); err != nil {
		t.Fatal(err)
	}
	peerEnc, _ := dsp.NewEncoder(dsp.DefaultBitrate)
	peerTone := &sine{hz: jsToneHz}
	pkt := make([]byte, dsp.MaxPacketBytes)
	go pace(ctx, func() {
		n, err := peerEnc.Encode(peerTone.frame(audio.OutRate), pkt)
		if err == nil {
			_ = peerTrack.WriteSample(media.Sample{Data: bytes.Clone(pkt[:n]), Duration: audio.FrameDuration}, nil)
		}
	})

	// The eavesdropper holds no keys.
	eve := &listener{}
	eveRoom, err := lksdk.ConnectToRoomWithToken(sfuA, liveToken(t, "eve"), &lksdk.RoomCallback{
		ParticipantCallback: lksdk.ParticipantCallback{
			OnTrackSubscribed: func(tr *webrtc.TrackRemote, _ *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
				if rp.Identity() == "sorana" {
					go eve.listen(tr, nil)
				}
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eveRoom.Disconnect()

	// Sorana.
	var (
		evMu   sync.Mutex
		events []Event
		inMu   sync.Mutex
		in     []int16
	)
	tok := liveToken(t, "sorana")
	tp, err := New(Config{
		Endpoints: []Endpoint{
			{URL: sfuA, Token: tok, Purpose: Publish},
			{URL: sfuB, Token: tok, Purpose: Subscribe},
			{URL: sfuA, Token: tok, Purpose: Subscribe},
		},
		Encrypted: true,
		Keys: []calltransport.Key{
			{Identity: "sorana", Index: 0, Secret: sorana0},
			{Identity: "peer", Index: 0, Secret: peer0},
		},
		Clock: clock.Real(),
		OnEvent: func(e Event) {
			evMu.Lock()
			events = append(events, e)
			evMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tp.specs) != 2 {
		t.Fatalf("%d connections planned, want 2", len(tp.specs))
	}
	if err := tp.Start(ctx, func(f audio.Frame) {
		inMu.Lock()
		in = append(in, f...)
		inMu.Unlock()
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tp.Close() }()
	soranaTone := &sine{hz: soranaToneHz}
	go pace(ctx, func() { _ = tp.Publish(soranaTone.frame(audio.OutRate)) })
	window := func() []int16 {
		inMu.Lock()
		defer inMu.Unlock()
		w := in
		in = nil
		return w
	}

	settle := func(d time.Duration) {
		time.Sleep(d)
		window()
		heard.window()
		eve.window()
	}
	phase := func(name string, wantSoranaKID byte) {
		t.Helper()
		time.Sleep(3 * time.Second)
		wantHearing(t, name+": Sorana hears the peer", window(), jsToneHz)
		pcm, kids, failed := heard.window()
		wantHearing(t, name+": the peer hears Sorana", pcm, soranaToneHz)
		if failed > 0 || len(kids) != 1 || kids[wantSoranaKID] == 0 {
			t.Errorf("%s: the peer saw KIDs %v with %d decrypt failures; want only KID %d", name, kids, failed, wantSoranaKID)
		}
		raw, _, _ := eve.window()
		db, frac := toneOf(raw, soranaToneHz, audio.InRate)
		t.Logf("%s: eavesdropper decodes %d samples at %.1f dBFS, %.3f at %v Hz", name, len(raw), db, frac, soranaToneHz)
		if frac > 0.05 {
			t.Errorf("%s: the eavesdropper hears Sorana's tone", name)
		}
	}

	settle(3 * time.Second) // ICE, subscriptions, decoder start-up
	phase("key 0", 0)

	// Sorana rotates: the peer gets key 1 first, Sorana uses it 1 s after
	// UpdateKeys.
	d, _ := deriveKey(sorana1)
	soranaRing.install(1, d)
	if err := tp.UpdateKeys([]calltransport.Key{
		{Identity: "sorana", Index: 0, Secret: sorana0},
		{Identity: "sorana", Index: 1, Secret: sorana1},
		{Identity: "peer", Index: 0, Secret: peer0},
		{Identity: "peer", Index: 1, Secret: peer1},
	}); err != nil {
		t.Fatal(err)
	}
	settle(DefaultRotationDelay + 500*time.Millisecond)
	// The peer rotates; Sorana already holds its key 1.
	d, _ = deriveKey(peer1)
	peerRing.install(1, d)
	_ = peerRing.activate(1)
	settle(500 * time.Millisecond)
	phase("key 1", 1)
	t.Logf("RTT to SFU A: %v", tp.RTT())

	evMu.Lock()
	for _, e := range events {
		if e.Kind == KeyMissing {
			t.Errorf("unexpected event %+v", e)
		}
	}
	evMu.Unlock()

	// A second connection as Sorana's identity on SFU A gets Sorana's
	// connection kicked; the transport must notice although writes keep
	// succeeding.
	dup, err := lksdk.ConnectToRoomWithToken(sfuA, tok, &lksdk.RoomCallback{}, lksdk.WithAutoSubscribe(false))
	if err != nil {
		t.Fatal(err)
	}
	defer dup.Disconnect()
	select {
	case <-tp.Done():
		t.Logf("transport stopped: %v", tp.Err())
		if tp.Err() == nil {
			t.Error("the kick ended the transport without an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the transport did not notice the duplicate-identity kick")
	}
	if err := tp.Close(); err != nil {
		t.Fatal(err)
	}
}
