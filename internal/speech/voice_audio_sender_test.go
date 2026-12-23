package speech

import (
	"bytes"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
)

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

type stubAudioProvider struct {
	mu     sync.Mutex
	frames [][]byte
	closed atomic.Int32
}

func (p *stubAudioProvider) ProvideOpusFrame() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.frames) == 0 {
		return nil, io.EOF
	}
	f := p.frames[0]
	p.frames = p.frames[1:]
	return f, nil
}

func (p *stubAudioProvider) Close() { p.closed.Add(1) }

type stubDaveReady struct {
	godave.Session
}

func (stubDaveReady) Ready() bool { return true }

type recordingUDP struct {
	voice.UDPConn
	mu     sync.Mutex
	writes [][]byte
}

func (u *recordingUDP) Write(p []byte) (int, error) {
	u.mu.Lock()
	u.writes = append(u.writes, append([]byte(nil), p...))
	u.mu.Unlock()
	return len(p), nil
}

type stubSenderConn struct {
	voice.Conn
	dave        godave.Session
	udp         voice.UDPConn
	speakingFn  func(voice.SpeakingFlags) error
	mu          sync.Mutex
	speakingLog []voice.SpeakingFlags
}

func (c *stubSenderConn) DAVE() godave.Session { return c.dave }
func (c *stubSenderConn) UDP() voice.UDPConn   { return c.udp }
func (c *stubSenderConn) SetSpeaking(_ context.Context, flags voice.SpeakingFlags) error {
	if c.speakingFn != nil {
		if err := c.speakingFn(flags); err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.speakingLog = append(c.speakingLog, flags)
	c.mu.Unlock()
	return nil
}

func TestVoiceAudioSenderImmediateCloseNoPanicAndIdempotent(t *testing.T) {
	prov := &stubAudioProvider{}
	sender := NewVoiceAudioSender(nil, prov, &stubSenderConn{dave: stubDaveReady{}, udp: &recordingUDP{}})
	sender.Open()
	sender.Close()
	sender.Close()
	if prov.closed.Load() != 1 {
		t.Fatalf("expected provider closed once, got %d", prov.closed.Load())
	}

	nilSender := NewVoiceAudioSender(nil, nil, nil)
	nilSender.Open()
	nilSender.Close()
}

func TestVoiceAudioSenderSurvivesTransientReconnectAndRetriesSpeaking(t *testing.T) {
	prov := &stubAudioProvider{
		frames: [][]byte{{0x01, 0x02}, {0x03, 0x04}},
	}
	udp := &recordingUDP{}
	var speakingAttempts atomic.Int32
	conn := &stubSenderConn{
		dave: stubDaveReady{},
		udp:  udp,
		speakingFn: func(flags voice.SpeakingFlags) error {
			if flags == voice.SpeakingFlagMicrophone && speakingAttempts.Add(1) <= 2 {
				return discord.ErrShardNotReady
			}
			return nil
		},
	}

	sender := NewVoiceAudioSender(nil, prov, conn)
	sender.Open()
	defer sender.Close()

	waitUntil(t, 2*time.Second, "speaking retry + frames + silence + speaking stop", func() bool {
		conn.mu.Lock()
		nSpeak := len(conn.speakingLog)
		var last voice.SpeakingFlags
		if nSpeak > 0 {
			last = conn.speakingLog[nSpeak-1]
		}
		conn.mu.Unlock()
		return nSpeak >= 2 && last == voice.SpeakingFlagNone
	})

	if prov.closed.Load() != 0 {
		t.Fatalf("expected transient ErrShardNotReady NOT to close opusProvider, got %d closes", prov.closed.Load())
	}
	if speakingAttempts.Load() < 3 {
		t.Fatalf("expected SetSpeaking(Microphone) retried until success (>=3), got %d", speakingAttempts.Load())
	}

	udp.mu.Lock()
	defer udp.mu.Unlock()
	if len(udp.writes) != 7 { // 2 speech frames + 5 silence frames
		t.Fatalf("expected 7 UDP writes (2 speech + 5 silence), got %d", len(udp.writes))
	}
	if !bytes.Equal(udp.writes[0], []byte{0x01, 0x02}) || !bytes.Equal(udp.writes[1], []byte{0x03, 0x04}) {
		t.Fatalf("unexpected speech frames written: %x, %x", udp.writes[0], udp.writes[1])
	}
	for i := 2; i < 7; i++ {
		if !bytes.Equal(udp.writes[i], voice.SilenceAudioFrame) {
			t.Fatalf("expected silence frame at index %d, got %x", i, udp.writes[i])
		}
	}
}

type countingDave struct {
	godave.Session
	ready atomic.Bool
	calls atomic.Int32
}

func (d *countingDave) Ready() bool {
	d.calls.Add(1)
	return d.ready.Load()
}

func TestVoiceAudioSenderZeroHzIdleParkAndInstantWake(t *testing.T) {
	stream := newSessionOpusProvider()
	dave := &countingDave{}
	dave.ready.Store(true)
	udp := &recordingUDP{}
	conn := &stubSenderConn{dave: dave, udp: udp}

	sender := NewVoiceAudioSender(nil, stream, conn)
	sender.Open()
	defer sender.Close()

	// Wait for the initial 5 startup silence frames to finish flushing.
	waitUntil(t, 2*time.Second, "initial 5 silence frames flushed", func() bool {
		udp.mu.Lock()
		defer udp.mu.Unlock()
		return len(udp.writes) == 5
	})
	// Allow one tick for the sender goroutine to enter the 0 Hz parked select.
	time.Sleep(40 * time.Millisecond)

	callsBeforePark := dave.calls.Load()
	time.Sleep(150 * time.Millisecond)
	callsAfterPark := dave.calls.Load()
	if callsAfterPark != callsBeforePark {
		t.Fatalf("expected 0 dave.Ready() CGO calls while parked, got %d -> %d", callsBeforePark, callsAfterPark)
	}

	// Inject an utterance -> sender wakes immediately and transmits 2 speech + 5 silence frames.
	stream.SetUtterance(newUtteranceOpusProvider(makeDummyOpusLE32(2)))
	waitUntil(t, 2*time.Second, "utterance playback and speaking stop", func() bool {
		conn.mu.Lock()
		n := len(conn.speakingLog)
		var last voice.SpeakingFlags
		if n > 0 {
			last = conn.speakingLog[n-1]
		}
		conn.mu.Unlock()
		return n >= 2 && last == voice.SpeakingFlagNone
	})

	udp.mu.Lock()
	totalWrites := len(udp.writes)
	udp.mu.Unlock()
	if totalWrites != 12 { // 5 initial silence + 2 speech + 5 trailing silence
		t.Fatalf("expected 12 UDP writes total, got %d", totalWrites)
	}

	// Must re-park cleanly at 0 Hz after speaking stops.
	time.Sleep(40 * time.Millisecond)
	callsAfterSpeech := dave.calls.Load()
	time.Sleep(150 * time.Millisecond)
	if got := dave.calls.Load(); got != callsAfterSpeech {
		t.Fatalf("expected 0 dave.Ready() calls after returning to idle park, got %d -> %d", callsAfterSpeech, got)
	}
}

func TestVoiceAudioSenderStaysActiveWhileDaveNotReadyOrSpeakingStopRetries(t *testing.T) {
	stream := newSessionOpusProvider()
	dave := &countingDave{}
	dave.ready.Store(false)
	udp := &recordingUDP{}
	var stopFails atomic.Int32
	conn := &stubSenderConn{
		dave: dave,
		udp:  udp,
		speakingFn: func(flags voice.SpeakingFlags) error {
			if flags == voice.SpeakingFlagNone && stopFails.Add(1) == 1 {
				return discord.ErrShardNotReady
			}
			return nil
		},
	}

	sender := NewVoiceAudioSender(nil, stream, conn)
	sender.Open()
	defer sender.Close()

	// While DAVE is not ready, initial silence frames must wait (not drop or park prematurely).
	time.Sleep(60 * time.Millisecond)
	udp.mu.Lock()
	if len(udp.writes) != 0 {
		udp.mu.Unlock()
		t.Fatalf("expected 0 writes before dave.Ready(), got %d", len(udp.writes))
	}
	udp.mu.Unlock()

	dave.ready.Store(true)
	stream.SetUtterance(newUtteranceOpusProvider(makeDummyOpusLE32(1)))

	waitUntil(t, 2*time.Second, "speaking stop retried and succeeded", func() bool {
		conn.mu.Lock()
		n := len(conn.speakingLog)
		var last voice.SpeakingFlags
		if n > 0 {
			last = conn.speakingLog[n-1]
		}
		conn.mu.Unlock()
		return n >= 2 && last == voice.SpeakingFlagNone
	})
	if stopFails.Load() < 2 {
		t.Fatalf("expected SetSpeaking(None) retried after ErrShardNotReady, attempts=%d", stopFails.Load())
	}
}

func TestVoiceAudioSenderCloseWhileParkedRaceFree(t *testing.T) {
	stream := newSessionOpusProvider()
	dave := &countingDave{}
	dave.ready.Store(true)
	udp := &recordingUDP{}
	sender := NewVoiceAudioSender(nil, stream, &stubSenderConn{dave: dave, udp: udp})
	sender.Open()
	waitUntil(t, 2*time.Second, "initial silence flushed", func() bool {
		udp.mu.Lock()
		defer udp.mu.Unlock()
		return len(udp.writes) == 5
	})
	time.Sleep(40 * time.Millisecond)
	sender.Close()
	sender.Close()
}
