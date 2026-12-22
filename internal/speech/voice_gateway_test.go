package speech

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
	"github.com/gorilla/websocket"
)

func newTestReliableGW(srvURL string, closeFn voice.CloseHandlerFunc) (*reliableVoiceGateway, voice.State) {
	endpoint := strings.TrimPrefix(srvURL, "http://")
	gw := newReliableVoiceGateway(nil, nil, nil, closeFn)
	gw.scheme = "ws"
	gw.baseReconnectDelay = 15 * time.Millisecond
	gw.maxReconnectDelay = 50 * time.Millisecond
	state := voice.State{
		GuildID:   snowflake.ID(100),
		UserID:    snowflake.ID(200),
		ChannelID: snowflake.ID(300),
		SessionID: "sess-1",
		Token:     "tok-1",
		Endpoint:  endpoint,
	}
	return gw, state
}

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

func TestReliableVoiceGatewayFastACKNeverFalseZombies(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var (
		conns       atomic.Int32
		acksSent    atomic.Int32
		firstSeqAck atomic.Int32
	)
	firstSeqAck.Store(-999)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		conns.Add(1)

		_ = c.WriteJSON(map[string]any{"op": 8, "d": map[string]any{"heartbeat_interval": 60}})
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var msg struct {
				Op int             `json:"op"`
				D  json.RawMessage `json:"d"`
			}
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}
			switch msg.Op {
			case 0: // Identify
				_ = c.WriteJSON(map[string]any{
					"op": 2,
					"d":  map[string]any{"ssrc": 1234, "ip": "127.0.0.1", "port": 50000, "modes": []string{"aead_xchacha20_poly1305_rtpsize"}},
				})
			case 3: // Heartbeat
				var hb struct {
					T      int64 `json:"t"`
					SeqAck int   `json:"seq_ack"`
				}
				_ = json.Unmarshal(msg.D, &hb)
				firstSeqAck.CompareAndSwap(-999, int32(hb.SeqAck))
				_ = c.WriteJSON(map[string]any{"op": 6, "d": map[string]any{"t": hb.T}})
				acksSent.Add(1)
			}
		}
	}))
	defer srv.Close()

	var closeCalls atomic.Int32
	gw, state := newTestReliableGW(srv.URL, func(voice.Gateway, error) {
		closeCalls.Add(1)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := gw.Open(ctx, state); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer gw.Close()

	waitUntil(t, 3*time.Second, "6 fast heartbeat ACKs", func() bool {
		return acksSent.Load() >= 6
	})

	if conns.Load() != 1 {
		t.Fatalf("expected 1 connection (zero false zombie reconnects), got %d", conns.Load())
	}
	if closeCalls.Load() != 0 {
		t.Fatalf("expected 0 closeHandler calls, got %d", closeCalls.Load())
	}
	if gw.Status() != voice.StatusReady {
		t.Fatalf("expected StatusReady, got %v", gw.Status())
	}
	if firstSeqAck.Load() != -1 {
		t.Fatalf("expected initial heartbeat seq_ack=-1, got %d", firstSeqAck.Load())
	}
	if gw.Latency() < 0 {
		t.Fatalf("expected non-negative latency, got %v", gw.Latency())
	}
}

func TestReliableVoiceGatewayV8SeqAndResumeSeqAck(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var (
		connCount     atomic.Int32
		mu            sync.Mutex
		resumeRaw     string
		resumeChecked = make(chan struct{}, 1)
		gwRef         atomic.Pointer[reliableVoiceGateway]
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		idx := connCount.Add(1)

		_ = c.WriteJSON(map[string]any{"op": 8, "d": map[string]any{"heartbeat_interval": 60000}})
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var msg struct {
				Op int             `json:"op"`
				D  json.RawMessage `json:"d"`
			}
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}
			switch msg.Op {
			case 0: // Identify (conn 1)
				_ = c.WriteJSON(map[string]any{
					"op": 2,
					"d":  map[string]any{"ssrc": 555, "ip": "127.0.0.1", "port": 50000, "modes": []string{"aead_xchacha20_poly1305_rtpsize"}},
				})
				// Send numbered Voice Gateway v8 JSON event with "seq": 7.
				_ = c.WriteJSON(map[string]any{"op": 11, "seq": 7, "d": map[string]any{"user_ids": []string{}}})
				go func() {
					deadline := time.Now().Add(2 * time.Second)
					for time.Now().Before(deadline) {
						if gw := gwRef.Load(); gw != nil && gw.getSeq() == 7 {
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
					_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "restart"))
					_ = c.Close()
				}()
			case 7: // Resume (conn 2)
				mu.Lock()
				resumeRaw = string(msg.D)
				mu.Unlock()
				_ = c.WriteJSON(map[string]any{"op": 9, "d": nil})
				if idx == 2 {
					select {
					case resumeChecked <- struct{}{}:
					default:
					}
				}
			}
		}
	}))
	defer srv.Close()

	var closeCalls atomic.Int32
	gw, state := newTestReliableGW(srv.URL, func(voice.Gateway, error) {
		closeCalls.Add(1)
	})
	gwRef.Store(gw)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := gw.Open(ctx, state); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer gw.Close()

	select {
	case <-resumeChecked:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for v8 Resume on conn 2")
	}

	mu.Lock()
	raw := resumeRaw
	mu.Unlock()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("unmarshal resume payload %q: %v", raw, err)
	}
	if _, hasOldSeq := parsed["seq"]; hasOldSeq {
		t.Fatalf("resume payload must not contain wrong field 'seq': %s", raw)
	}
	seqAck, ok := parsed["seq_ack"].(float64)
	if !ok || int(seqAck) != 7 {
		t.Fatalf("expected resume payload seq_ack=7, got %s", raw)
	}

	waitUntil(t, 2*time.Second, "StatusReady after Resume", func() bool {
		return gw.Status() == voice.StatusReady
	})
	if closeCalls.Load() != 0 {
		t.Fatalf("expected 0 closeHandler calls during successful Resume, got %d", closeCalls.Load())
	}
}

func TestReliableVoiceGatewayGenuineMissingACKReconnects(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var (
		connCount atomic.Int32
		resumed   = make(chan struct{}, 1)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		idx := connCount.Add(1)

		_ = c.WriteJSON(map[string]any{"op": 8, "d": map[string]any{"heartbeat_interval": 60}})
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var msg struct {
				Op int `json:"op"`
			}
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}
			switch msg.Op {
			case 0: // Identify
				_ = c.WriteJSON(map[string]any{
					"op": 2,
					"d":  map[string]any{"ssrc": 777, "ip": "127.0.0.1", "port": 50000, "modes": []string{"aead_xchacha20_poly1305_rtpsize"}},
				})
				_ = c.WriteJSON(map[string]any{"op": 11, "seq": 1, "d": map[string]any{"user_ids": []string{}}})
			case 3:
				// Withhold ACK on conn 1 to force genuine zombie detection.
				if idx >= 2 {
					var hb struct {
						D struct {
							T int64 `json:"t"`
						} `json:"d"`
					}
					_ = json.Unmarshal(data, &hb)
					_ = c.WriteJSON(map[string]any{"op": 6, "d": map[string]any{"t": hb.D.T}})
				}
			case 7: // Resume
				_ = c.WriteJSON(map[string]any{"op": 9, "d": nil})
				select {
				case resumed <- struct{}{}:
				default:
				}
			}
		}
	}))
	defer srv.Close()

	gw, state := newTestReliableGW(srv.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := gw.Open(ctx, state); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer gw.Close()

	select {
	case <-resumed:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for zombie reconnect Resume")
	}
	waitUntil(t, 2*time.Second, "StatusReady after zombie Resume", func() bool {
		return gw.Status() == voice.StatusReady
	})
}

func TestReliableVoiceGatewayNonReconnectable4006ResetsStateAndNotifiesCloseHandler(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var gwRef atomic.Pointer[reliableVoiceGateway]

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(map[string]any{"op": 8, "d": map[string]any{"heartbeat_interval": 60000}})
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var msg struct {
				Op int `json:"op"`
			}
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}
			if msg.Op == 0 {
				_ = c.WriteJSON(map[string]any{
					"op": 2,
					"d":  map[string]any{"ssrc": 42, "ip": "127.0.0.1", "port": 50000, "modes": []string{"aead_xchacha20_poly1305_rtpsize"}},
				})
				_ = c.WriteJSON(map[string]any{"op": 11, "seq": 5, "d": map[string]any{"user_ids": []string{}}})
				go func() {
					deadline := time.Now().Add(2 * time.Second)
					for time.Now().Before(deadline) {
						if gw := gwRef.Load(); gw != nil && gw.getSeq() == 5 {
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
					_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(4006, "Session is no longer valid."))
					_ = c.Close()
				}()
			}
		}
	}))
	defer srv.Close()

	closeCh := make(chan error, 1)
	gw, state := newTestReliableGW(srv.URL, func(_ voice.Gateway, err error) {
		closeCh <- err
	})
	gwRef.Store(gw)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := gw.Open(ctx, state); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer gw.Close()

	select {
	case err := <-closeCh:
		var ce *websocket.CloseError
		if !errors.As(err, &ce) || ce.Code != 4006 {
			t.Fatalf("expected close code 4006, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for closeHandler with 4006")
	}
	if gw.SSRC() != 0 || gw.getSeq() != -1 {
		t.Fatalf("expected resume state reset (ssrc=0, seq=-1), got ssrc=%d seq=%d", gw.SSRC(), gw.getSeq())
	}
}

func TestReliableVoiceGatewayBinaryDaveFrames(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var (
		mu       sync.Mutex
		received [][]byte
		gotBoth  = make(chan struct{}, 1)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteJSON(map[string]any{"op": 8, "d": map[string]any{"heartbeat_interval": 60000}})
		for {
			mt, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.TextMessage {
				var msg struct {
					Op int `json:"op"`
				}
				if json.Unmarshal(data, &msg) == nil && msg.Op == 0 {
					_ = c.WriteJSON(map[string]any{
						"op": 2,
						"d":  map[string]any{"ssrc": 99, "ip": "127.0.0.1", "port": 50000, "modes": []string{"aead_xchacha20_poly1305_rtpsize"}},
					})
					// Binary frame with uint16 seq=0 (wraparound edge case) and opcode=25.
					_ = c.WriteMessage(websocket.BinaryMessage, []byte{0x00, 0x00, byte(voice.OpcodeDaveMLSExternalSenderPackage), 0xAA, 0xBB})
				}
			} else if mt == websocket.BinaryMessage {
				mu.Lock()
				received = append(received, append([]byte(nil), data...))
				n := len(received)
				mu.Unlock()
				if n == 2 {
					select {
					case gotBoth <- struct{}{}:
					default:
					}
				}
			}
		}
	}))
	defer srv.Close()

	gw, state := newTestReliableGW(srv.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := gw.Open(ctx, state); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer gw.Close()

	waitUntil(t, 2*time.Second, "binary seq=0 recorded", func() bool {
		return gw.getSeq() == 0
	})

	if err := gw.Send(ctx, voice.OpcodeDaveMLSKeyPackage, voice.GatewayMessageDataDaveMLSKeyPackage{0x01, 0x02}); err != nil {
		t.Fatalf("Send key package: %v", err)
	}
	if err := gw.Send(ctx, voice.OpcodeDaveMLSCommitWelcome, voice.GatewayMessageDataDaveMLSCommitWelcome{0x03, 0x04}); err != nil {
		t.Fatalf("Send commit welcome: %v", err)
	}

	select {
	case <-gotBoth:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for binary DAVE frames")
	}
	mu.Lock()
	defer mu.Unlock()
	if !bytes.Equal(received[0], []byte{byte(voice.OpcodeDaveMLSKeyPackage), 0x01, 0x02}) {
		t.Fatalf("unexpected key package frame: %x", received[0])
	}
	if !bytes.Equal(received[1], []byte{byte(voice.OpcodeDaveMLSCommitWelcome), 0x03, 0x04}) {
		t.Fatalf("unexpected commit welcome frame: %x", received[1])
	}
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
