package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/platform/store"
)

type fakeVoiceConn struct {
	voice.Conn
	openCh      chan snowflake.ID
	closeCh     chan struct{}
	openGate    chan struct{}
	openErr     error
	providerSeq atomic.Int32
}

func (f *fakeVoiceConn) Open(_ context.Context, channelID snowflake.ID, _, _ bool) error {
	if f.openErr != nil {
		return f.openErr
	}
	f.openCh <- channelID
	if f.openGate != nil {
		<-f.openGate
	}
	return nil
}

func (f *fakeVoiceConn) Close(_ context.Context) {
	f.closeCh <- struct{}{}
}

func (f *fakeVoiceConn) SetOpusFrameProvider(_ voice.OpusFrameProvider) {
	f.providerSeq.Add(1)
}

type fakeVoiceMgr struct {
	conn     *fakeVoiceConn
	createFn func(guildID snowflake.ID) voice.Conn
}

func (m *fakeVoiceMgr) CreateConn(guildID snowflake.ID) voice.Conn {
	if m.createFn != nil {
		return m.createFn(guildID)
	}
	return m.conn
}
func (m *fakeVoiceMgr) GetConn(_ snowflake.ID) voice.Conn { return m.conn }
func (m *fakeVoiceMgr) Close(_ context.Context)           {}

type fakeOpusEncoder struct{}

func (*fakeOpusEncoder) EncodePCM48kStereo(pcm []byte) ([]byte, error) {
	// Emit 2 valid length-prefixed dummy Opus frames (4-byte LE length + payload).
	var buf bytes.Buffer
	for i := 0; i < 2; i++ {
		frame := []byte{0xF8, 0xFF, 0xFE}
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(frame)))
		buf.Write(hdr[:])
		buf.Write(frame)
	}
	return buf.Bytes(), nil
}

func makeTestWAV48kStereo(samples int) []byte {
	dataLen := samples * 2 * 2
	buf := make([]byte, 44+dataLen)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataLen))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)     // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 2)     // stereo
	binary.LittleEndian.PutUint32(buf[24:28], 48000) // 48 kHz
	binary.LittleEndian.PutUint32(buf[28:32], 48000*4)
	binary.LittleEndian.PutUint16(buf[32:34], 4)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataLen))
	return buf
}

func TestCatalogWhitelistAndChunker(t *testing.T) {
	for _, id := range []int{3, 1, 7, 5} {
		if _, ok := ValidateStyleID(id); !ok {
			t.Fatalf("expected 0.vvm style %d to be allowed", id)
		}
	}
	// Whisper (22) and Herohero (75) live in 5.vvm / 15.vvm and must be rejected.
	for _, bad := range []int{22, 75, 0, 99} {
		if _, ok := ValidateStyleID(bad); ok {
			t.Fatalf("expected non-0.vvm style %d to be rejected", bad)
		}
	}

	raw := "テスト https://example.com/a/b/c <@123456> <:zunda:9999> ```go\nfmt.Println()\n``` " +
		strings.Repeat("あいうえお、かきくけこ。", 15)
	chunks := ChunkText(raw, 90)
	if len(chunks) < 2 {
		t.Fatalf("expected multi-chunk output, got %d", len(chunks))
	}
	for i, c := range chunks {
		if n := utf8.RuneCountInString(c); n > 90 || n == 0 {
			t.Fatalf("chunk %d out of bounds (%d runes): %q", i, n, c)
		}
	}
}

func TestWakeupGateAndCacheHitBypassAnd48kHzQuery(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close(ctx)

	var versionCalls atomic.Int32
	var queryVerified atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			n := versionCalls.Add(1)
			if n < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.21.0"`))
		case "/audio_query":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accent_phrases":[],"speedScale":1.0,"outputSamplingRate":24000,"outputStereo":false}`))
		case "/synthesis":
			var body bytes.Buffer
			_, _ = io.Copy(&body, r.Body)
			if strings.Contains(body.String(), `"outputSamplingRate":48000`) &&
				strings.Contains(body.String(), `"outputStereo":true`) {
				queryVerified.Store(true)
			}
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(makeTestWAV48kStereo(960))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	wakeup := NewWakeupGate(srv.URL, nil, WithWakeupBackoff(5*time.Millisecond, 20*time.Millisecond, time.Second))
	vv := NewVoicevoxClient(srv.URL, wakeup, st, nil, WithOpusEncoder(&fakeOpusEncoder{}))

	// Cold start miss wakes VOICEVOX via /version retries, requests 48kHz stereo, caches Opus blob.
	blob1, hit1, err := vv.Synthesize(ctx, "こんにちは", 3, 1.0, DefaultVolumePercent)
	if err != nil || hit1 || len(blob1) == 0 {
		t.Fatalf("expected cold miss synthesis success, got hit=%v len=%d err=%v", hit1, len(blob1), err)
	}
	if versionCalls.Load() != 3 {
		t.Fatalf("expected 3 /version probes, got %d", versionCalls.Load())
	}
	if !queryVerified.Load() {
		t.Fatal("expected /synthesis request to carry outputSamplingRate:48000 and outputStereo:true")
	}

	// Second call with identical text+style+speed+volume MUST hit tts_cache.db WITHOUT touching VOICEVOX!
	callsBeforeHit := versionCalls.Load()
	blob2, hit2, err := vv.Synthesize(ctx, "こんにちは", 3, 1.0, DefaultVolumePercent)
	if err != nil || !hit2 || !bytes.Equal(blob1, blob2) {
		t.Fatalf("expected cache hit with matching blob, got hit=%v err=%v", hit2, err)
	}
	if versionCalls.Load() != callsBeforeHit {
		t.Fatal("cache hit must not wake VOICEVOX")
	}

	// Disallowed style ID must error immediately.
	if _, _, err := vv.Synthesize(ctx, "だめ", 22, 1.0, DefaultVolumePercent); !errors.Is(err, ErrUnsupportedStyle) {
		t.Fatalf("expected ErrUnsupportedStyle for style 22, got %v", err)
	}
}

func TestGuildQueueCapacityAndUtteranceProviderEOF(t *testing.T) {
	q := NewGuildQueue(32)
	for i := 0; i < 32; i++ {
		if err := q.Push(UtteranceTask{Text: "hi", StyleID: 3, SpeedScale: 1.0}); err != nil {
			t.Fatalf("push %d failed: %v", i, err)
		}
	}
	if err := q.Push(UtteranceTask{Text: "overflow", StyleID: 3, SpeedScale: 1.0}); !errors.Is(err, ErrGuildQueueFull) {
		t.Fatalf("expected ErrGuildQueueFull on 33rd push, got %v", err)
	}

	blob, _ := (&fakeOpusEncoder{}).EncodePCM48kStereo([]byte{1, 2, 3, 4})
	prov := newUtteranceOpusProvider(blob)

	f1, err1 := prov.ProvideOpusFrame()
	if err1 != nil || len(f1) != 3 {
		t.Fatalf("frame 1 failed: len=%d err=%v", len(f1), err1)
	}
	f2, err2 := prov.ProvideOpusFrame()
	if err2 != nil || len(f2) != 3 {
		t.Fatalf("frame 2 failed: len=%d err=%v", len(f2), err2)
	}
	// Third call must return EXACT unwrapped io.EOF (critical for disgo audio_sender silence tail) and close Done().
	_, err3 := prov.ProvideOpusFrame()
	if err3 != io.EOF {
		t.Fatalf("expected exact unwrapped io.EOF, got %v", err3)
	}
	select {
	case <-prov.Done():
	default:
		t.Fatal("expected Done() channel closed on EOF")
	}
}

func TestParseWAVRejectsWrongSampleRate(t *testing.T) {
	bad := makeTestWAV48kStereo(100)
	binary.LittleEndian.PutUint32(bad[24:28], 24000)
	if _, err := ParsePCM48kStereoWAV(bad); err == nil {
		t.Fatal("expected 24kHz WAV to be rejected")
	}
}

func TestVoiceStateEmptyLeaveAndMoveFollow(t *testing.T) {
	p := NewPipeline(nil, nil)
	botID := snowflake.ID(900)
	conn := &fakeVoiceConn{
		openCh:  make(chan snowflake.ID, 4),
		closeCh: make(chan struct{}, 4),
	}
	mgr := &fakeVoiceMgr{conn: conn}
	p.SetVoiceManager(mgr, botID)

	guildID := snowflake.ID(1)
	vc1 := snowflake.ID(10)
	vc2 := snowflake.ID(20)
	user1 := snowflake.ID(500)

	if discord.ChannelTypeGuildStageVoice == discord.ChannelTypeGuildVoice {
		t.Fatal("unexpected channel type constant")
	}

	// Join vc1 with Text-in-Voice monitoring vc1 and 1 human member.
	readyCh := make(chan error, 1)
	if err := p.Join(context.Background(), guildID, vc1, vc1, map[snowflake.ID]struct{}{user1: {}}, func(err error) {
		readyCh <- err
	}); err != nil {
		t.Fatalf("Join: %v", err)
	}
	if ch := <-conn.openCh; ch != vc1 {
		t.Fatalf("expected Open(%s), got %s", vc1, ch)
	}
	if err := <-readyCh; err != nil {
		t.Fatalf("ready err: %v", err)
	}

	// Bot is force-moved to vc2 -> must Close old conn, re-Open vc2, and retarget Text-in-Voice to vc2.
	p.HandleVoiceStateUpdate(discord.VoiceState{
		GuildID:   guildID,
		UserID:    botID,
		ChannelID: &vc2,
	}, true)

	select {
	case <-conn.closeCh:
	case <-time.After(time.Second):
		t.Fatal("expected old conn Close on forced VC move")
	}
	select {
	case ch := <-conn.openCh:
		if ch != vc2 {
			t.Fatalf("expected re-Open on %s, got %s", vc2, ch)
		}
	case <-time.After(time.Second):
		t.Fatal("expected new conn Open on forced VC move")
	}

	gotVC, gotTC, ok := p.MonitoredChannels(guildID)
	if !ok || gotVC != vc2 || gotTC != vc2 {
		t.Fatalf("expected monitored channels retargeted to (%s,%s), got (%s,%s) ok=%v", vc2, vc2, gotVC, gotTC, ok)
	}

	// Last human leaves VC -> bot must auto-leave immediately.
	p.HandleVoiceStateUpdate(discord.VoiceState{
		GuildID:   guildID,
		UserID:    user1,
		ChannelID: nil,
	}, false)

	select {
	case <-conn.closeCh:
	case <-time.After(time.Second):
		t.Fatal("expected auto-leave Close when VC becomes empty")
	}
	if _, _, connected := p.MonitoredChannels(guildID); connected {
		t.Fatal("expected session removed after empty VC auto-leave")
	}
}

func TestSanitizeDiscordTextStripsUnicodeEmojiAndPreservesJapanese(t *testing.T) {
	raw := "おはよう👍 🎉今日は☀️晴れ❗❗ まじ⁉️ 本当❓❔ 1️⃣ ｶﾀｶﾅｱｲｳ test123"
	got := SanitizeDiscordText(raw)
	want := "おはよう 今日は晴れ！ まじ！ 本当？ 1 ｶﾀｶﾅｱｲｳ test123"
	if got != want {
		t.Fatalf("SanitizeDiscordText(%q) = %q, want %q", raw, got, want)
	}

	if got2 := SanitizeDiscordText("すごい！！！ ほんと？？？ えっ⁉️❓ <:zunda:123456>"); got2 != "すごい！ ほんと？ えっ！？ zunda" {
		t.Fatalf("unexpected punctuation/custom-emoji sanitize: %q", got2)
	}

	emojiOnly := "👍 🎉 🇯🇵 ☀️ ➡️ ⌚ 🤷‍♂️ 🏃🏽‍♀️"
	sanitizedEmpty := SanitizeDiscordText(emojiOnly)
	if sanitizedEmpty != "" {
		t.Fatalf("expected empty sanitized text for emoji-only input, got %q", sanitizedEmpty)
	}
	if chunks := ChunkText(sanitizedEmpty, DefaultMaxChunkRunes); chunks != nil {
		t.Fatalf("expected nil chunks for emoji-only input, got %#v", chunks)
	}
}

func TestWakeupGateAwakeTTLAndRetryOnSleepingQuery(t *testing.T) {
	var (
		versionCalls atomic.Int32
		queryCalls   atomic.Int32
		queryMode    atomic.Int32 // 0: 200 OK, 1: 503 once then 200, 2: 400 Bad Request
		nowOffsetNs  atomic.Int64
	)

	baseTime := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		return baseTime.Add(time.Duration(nowOffsetNs.Load()))
	}

	wav := makeTestWAV48kStereo(100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/version":
			versionCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.25.1"`))
		case r.Method == http.MethodPost && r.URL.Path == "/audio_query":
			queryCalls.Add(1)
			switch queryMode.Load() {
			case 1:
				if queryMode.CompareAndSwap(1, 0) {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte("sleeping"))
					return
				}
			case 2:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("bad request"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"speedScale":1.0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/synthesis":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() {
		_ = st.Close(ctx)
	}()

	gate := NewWakeupGate(
		srv.URL,
		nil,
		WithWakeupAwakeTTL(5*time.Minute),
		WithWakeupClock(nowFn),
		WithWakeupBackoff(5*time.Millisecond, 10*time.Millisecond, time.Second),
	)
	vv := NewVoicevoxClient(srv.URL, gate, st, nil, WithOpusEncoder(&fakeOpusEncoder{}))

	// 1. Cold first request probes GET /version once.
	if _, hit, err := vv.Synthesize(ctx, "はじめまして", 3, 1.0, DefaultVolumePercent); err != nil || hit {
		t.Fatalf("first synthesis failed: hit=%v err=%v", hit, err)
	}
	if versionCalls.Load() != 1 || queryCalls.Load() != 1 {
		t.Fatalf("after 1st call: version=%d query=%d, want 1/1", versionCalls.Load(), queryCalls.Load())
	}

	// 2. Cache-miss synthesis within 5m TTL skips GET /version.
	nowOffsetNs.Store(int64(2 * time.Minute))
	if _, hit, err := vv.Synthesize(ctx, "こんにちは", 3, 1.0, DefaultVolumePercent); err != nil || hit {
		t.Fatalf("second synthesis failed: hit=%v err=%v", hit, err)
	}
	if versionCalls.Load() != 1 || queryCalls.Load() != 2 {
		t.Fatalf("within TTL: version=%d query=%d, want 1/2", versionCalls.Load(), queryCalls.Load())
	}

	// 3. After TTL expires (>= 5m), EnsureAwake probes GET /version again.
	nowOffsetNs.Store(int64(8 * time.Minute))
	if _, hit, err := vv.Synthesize(ctx, "こんばんは", 3, 1.0, DefaultVolumePercent); err != nil || hit {
		t.Fatalf("third synthesis failed: hit=%v err=%v", hit, err)
	}
	if versionCalls.Load() != 2 || queryCalls.Load() != 3 {
		t.Fatalf("after TTL expiry: version=%d query=%d, want 2/3", versionCalls.Load(), queryCalls.Load())
	}

	// 4. Container sleeps early within TTL -> /audio_query 503 triggers MarkPossiblySleeping + EnsureAwake + retry once.
	nowOffsetNs.Store(int64(9 * time.Minute))
	queryMode.Store(1)
	if _, hit, err := vv.Synthesize(ctx, "おやすみ", 3, 1.0, DefaultVolumePercent); err != nil || hit {
		t.Fatalf("fourth synthesis retry failed: hit=%v err=%v", hit, err)
	}
	if versionCalls.Load() != 3 || queryCalls.Load() != 5 {
		t.Fatalf("after 503 recovery: version=%d query=%d, want 3/5", versionCalls.Load(), queryCalls.Load())
	}

	// 5. Non-retryable 400 error does NOT trigger wakeup probe or retry.
	queryMode.Store(2)
	if _, _, err := vv.Synthesize(ctx, "エラー", 3, 1.0, DefaultVolumePercent); err == nil {
		t.Fatal("expected error on 400 Bad Request")
	}
	if versionCalls.Load() != 3 || queryCalls.Load() != 6 {
		t.Fatalf("after non-retryable 400: version=%d query=%d, want 3/6", versionCalls.Load(), queryCalls.Load())
	}
}

type capturingOpusEncoder struct {
	fakeOpusEncoder
	lastPCM []byte
}

func (e *capturingOpusEncoder) EncodePCM48kStereo(pcm []byte) ([]byte, error) {
	e.lastPCM = append([]byte(nil), pcm...)
	return e.fakeOpusEncoder.EncodePCM48kStereo(pcm)
}

func TestScalePCM16LEAndVolumeGain(t *testing.T) {
	cases := []struct {
		pct  int
		want float64
	}{
		{100, 0.40},
		{200, 0.80},
		{10, 0.04},
		{0, 0.40},
		{5, 0.40},
		{250, 0.40},
	}
	for _, tc := range cases {
		got := EffectiveVolumeGain(tc.pct)
		if math.Abs(got-tc.want) > 1e-9 {
			t.Fatalf("EffectiveVolumeGain(%d) = %v, want %v", tc.pct, got, tc.want)
		}
	}

	in := make([]byte, 4)
	pos10k, neg10k := int16(10000), int16(-10000)
	binary.LittleEndian.PutUint16(in[0:2], uint16(pos10k))
	binary.LittleEndian.PutUint16(in[2:4], uint16(neg10k))

	scaled := ScalePCM16LE(in, 0.40)
	s0 := int16(binary.LittleEndian.Uint16(scaled[0:2]))
	s1 := int16(binary.LittleEndian.Uint16(scaled[2:4]))
	if s0 != 4000 || s1 != -4000 {
		t.Fatalf("ScalePCM16LE(0.40) got [%d, %d], want [4000, -4000]", s0, s1)
	}

	loud := make([]byte, 4)
	pos30k, neg30k := int16(30000), int16(-30000)
	binary.LittleEndian.PutUint16(loud[0:2], uint16(pos30k))
	binary.LittleEndian.PutUint16(loud[2:4], uint16(neg30k))

	clamped := ScalePCM16LE(loud, 2.0)
	c0 := int16(binary.LittleEndian.Uint16(clamped[0:2]))
	c1 := int16(binary.LittleEndian.Uint16(clamped[2:4]))
	if c0 != math.MaxInt16 || c1 != math.MinInt16 {
		t.Fatalf("ScalePCM16LE clamp got [%d, %d], want [%d, %d]", c0, c1, math.MaxInt16, math.MinInt16)
	}

	muted := ScalePCM16LE(loud, 0)
	if !bytes.Equal(muted, make([]byte, 4)) {
		t.Fatalf("ScalePCM16LE(0) expected silence, got %x", muted)
	}
}

func TestSynthesizeVolumeScalingAndCacheIsolation(t *testing.T) {
	var synthCalls atomic.Int32
	wav := makeTestWAV48kStereo(4)
	// Write non-zero 16-bit PCM sample (+10000 / -10000) into the first frame.
	pos10k, neg10k := int16(10000), int16(-10000)
	binary.LittleEndian.PutUint16(wav[44:46], uint16(pos10k))
	binary.LittleEndian.PutUint16(wav[46:48], uint16(neg10k))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.25.1"`))
		case "/audio_query":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"speedScale":1.0}`))
		case "/synthesis":
			synthCalls.Add(1)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close(ctx) }()

	enc := &capturingOpusEncoder{}
	gate := NewWakeupGate(srv.URL, nil, WithWakeupBackoff(5*time.Millisecond, 10*time.Millisecond, time.Second))
	vv := NewVoicevoxClient(srv.URL, gate, st, nil, WithOpusEncoder(enc))

	// 1. Default 100% scales 10000 -> 4000 (0.40 base gain).
	blob100, hit1, err := vv.Synthesize(ctx, "音量テスト", 3, 1.0, 100)
	if err != nil || hit1 || len(blob100) == 0 {
		t.Fatalf("100%% synthesis failed: hit=%v err=%v", hit1, err)
	}
	if got := int16(binary.LittleEndian.Uint16(enc.lastPCM[0:2])); got != 4000 {
		t.Fatalf("expected 100%% scaled sample 4000, got %d", got)
	}

	// 2. 150% must miss cache and scale 10000 -> 6000 (0.60 gain).
	if _, hit2, err := vv.Synthesize(ctx, "音量テスト", 3, 1.0, 150); err != nil || hit2 {
		t.Fatalf("150%% synthesis expected miss & success: hit=%v err=%v", hit2, err)
	}
	if got := int16(binary.LittleEndian.Uint16(enc.lastPCM[0:2])); got != 6000 {
		t.Fatalf("expected 150%% scaled sample 6000, got %d", got)
	}
	if synthCalls.Load() != 2 {
		t.Fatalf("expected 2 VOICEVOX /synthesis calls, got %d", synthCalls.Load())
	}

	// 3. Repeating 100% must hit cache cleanly without calling VOICEVOX.
	blob100Again, hit3, err := vv.Synthesize(ctx, "音量テスト", 3, 1.0, 100)
	if err != nil || !hit3 || !bytes.Equal(blob100, blob100Again) {
		t.Fatalf("expected cache hit for 100%%: hit=%v err=%v", hit3, err)
	}
	if synthCalls.Load() != 2 {
		t.Fatalf("cache hit must not call /synthesis, got %d", synthCalls.Load())
	}
}

func TestSanitizeDiscordSpoilerLinksEmojiAndDictionaryAndChunkCap(t *testing.T) {
	raw := "> ## **重要** ||ネタバレ https://secret.example|| [公式サイト](https://example.com) <:super_zunda:123> ~~取消~~"
	got := SanitizeDiscordText(raw)
	want := "重要 伏せ字 公式サイト super zunda 取消"
	if got != want {
		t.Fatalf("SanitizeDiscordText(%q) = %q, want %q", raw, got, want)
	}

	if err := ValidateDictPattern("", false); err == nil {
		t.Fatal("expected empty dict pattern rejected")
	}
	if err := ValidateDictPattern(".*", true); err == nil {
		t.Fatal("expected empty-matching regex rejected")
	}
	if err := ValidateDictPattern("[invalid", true); err == nil {
		t.Fatal("expected invalid regex rejected")
	}

	rules := []DictRule{
		{Pattern: "VRChat", Reading: "ブイアールチャット"},
		{Pattern: "VRC", Reading: "ブイアールシー"},
		{Pattern: `(?i)w{2,}`, Reading: "わらわら", IsRegex: true},
	}
	chunks := ChunkTextWithDictionary("VRChat楽しいwww VRC最高", DefaultMaxChunkRunes, rules)
	if len(chunks) != 1 || chunks[0] != "ブイアールチャット楽しいわらわら ブイアールシー最高" {
		t.Fatalf("unexpected dictionary chunk output: %+v", chunks)
	}

	many := make([]string, 8)
	for i := range many {
		many[i] = strings.Repeat("あ", HardMaxChunkRunes)
	}
	capped := CapMessageChunks(many, DefaultMaxMessageChunks)
	if len(capped) != DefaultMaxMessageChunks {
		t.Fatalf("expected %d capped chunks, got %d", DefaultMaxMessageChunks, len(capped))
	}
	last := capped[len(capped)-1]
	if !strings.HasSuffix(last, "以下省略") || utf8.RuneCountInString(last) > HardMaxChunkRunes {
		t.Fatalf("unexpected capped final chunk: len=%d %q", utf8.RuneCountInString(last), last)
	}
}

type fakeInspector struct {
	stageChannels map[snowflake.ID]bool
	memberCounts  map[snowflake.ID]int
}

func (f *fakeInspector) IsStageChannel(channelID snowflake.ID) bool {
	return f.stageChannels[channelID]
}

func (f *fakeInspector) NonBotMemberCount(_ snowflake.ID, channelID snowflake.ID) (int, bool) {
	c, ok := f.memberCounts[channelID]
	return c, ok
}

type blockingSynth struct {
	started   chan struct{}
	cancelled chan struct{}
	blob      []byte
}

func (b *blockingSynth) Synthesize(ctx context.Context, _ string, _ int, _ float64, _ int) ([]byte, bool, error) {
	if b.started != nil {
		select {
		case b.started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		close(b.cancelled)
		return nil, false, ctx.Err()
	}
	return b.blob, false, nil
}

func TestPipelineRejoinForcedMoveTransientNilStageAndSkip(t *testing.T) {
	ctx := context.Background()
	blob, _ := (&fakeOpusEncoder{}).EncodePCM48kStereo([]byte{1, 2, 3, 4})
	p := NewPipeline(&blockingSynth{blob: blob}, nil)
	p.silenceFn = func() time.Duration { return 0 }

	conn := &fakeVoiceConn{
		openCh:  make(chan snowflake.ID, 8),
		closeCh: make(chan struct{}, 8),
	}
	mgr := &fakeVoiceMgr{conn: conn}
	botID := snowflake.ID(900)
	p.SetVoiceManager(mgr, botID)

	guildID := snowflake.ID(1)
	vc1 := snowflake.ID(10)
	vc2 := snowflake.ID(20)
	vcStage := snowflake.ID(30)
	tc1 := snowflake.ID(100)
	tc2 := snowflake.ID(200)

	ins := &fakeInspector{
		stageChannels: map[snowflake.ID]bool{vcStage: true},
		memberCounts:  map[snowflake.ID]int{vc1: 1, vc2: 2, vcStage: 1},
	}
	p.SetInspector(ins)

	// 1. Join vc1 monitoring tc1.
	ready1 := make(chan error, 1)
	if err := p.Join(ctx, guildID, vc1, tc1, nil, func(err error) { ready1 <- err }); err != nil {
		t.Fatalf("Join 1: %v", err)
	}
	<-conn.openCh
	if err := <-ready1; err != nil {
		t.Fatalf("ready 1: %v", err)
	}
	if conn.providerSeq.Load() != 1 {
		t.Fatalf("expected SetOpusFrameProvider called once per conn, got %d", conn.providerSeq.Load())
	}

	// 2. Re-join SAME VC with new text channel -> immediate update, zero Close/Open.
	ready2 := make(chan error, 1)
	if err := p.Join(ctx, guildID, vc1, tc2, nil, func(err error) { ready2 <- err }); err != nil {
		t.Fatalf("Join same VC: %v", err)
	}
	if err := <-ready2; err != nil {
		t.Fatalf("ready same VC: %v", err)
	}
	select {
	case <-conn.openCh:
		t.Fatal("same-VC rejoin must not reopen voice conn")
	case <-conn.closeCh:
		t.Fatal("same-VC rejoin must not close voice conn")
	default:
	}
	if _, gotTC, ok := p.MonitoredChannels(guildID); !ok || gotTC != tc2 {
		t.Fatalf("expected monitored text channel updated to %s, got %s (ok=%v)", tc2, gotTC, ok)
	}

	// 3. Forced move to vc2 + transient ChannelID==nil emitted while closing/reopening -> must NOT tear down!
	moveGate := make(chan struct{})
	conn.openGate = moveGate
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: botID, ChannelID: &vc2}, true)
	<-conn.closeCh
	if ch := <-conn.openCh; ch != vc2 {
		t.Fatalf("expected reopen on vc2, got %s", ch)
	}
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: botID, ChannelID: nil}, true)
	close(moveGate)
	// Wait for move completion to attach the new stream provider before resetting openGate.
	deadline := time.Now().Add(time.Second)
	for conn.providerSeq.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	conn.openGate = nil
	if conn.providerSeq.Load() != 2 {
		t.Fatalf("expected SetOpusFrameProvider called once on reopened conn (total 2), got %d", conn.providerSeq.Load())
	}
	if gotVC, _, ok := p.MonitoredChannels(guildID); !ok || gotVC != vc2 {
		t.Fatalf("transient nil VoiceStateUpdate broke forced move: vc=%s ok=%v", gotVC, ok)
	}

	// 4. Other member update in vc2 where inspector reports 2 members -> must NOT auto-leave!
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: snowflake.ID(777), ChannelID: nil}, false)
	if _, _, ok := p.MonitoredChannels(guildID); !ok {
		t.Fatal("must not auto-leave vc2 when inspector reports 2 non-bot members")
	}

	// 5. Enqueue multi-chunk message uses 1 queue entry; auto_read_text_in_voice toggle works.
	p.SetAutoReadVCChat(guildID, false)
	if p.ShouldReadChannel(guildID, vc2) {
		t.Fatal("expected VC chat disabled when auto_read_text_in_voice=false")
	}
	p.SetAutoReadVCChat(guildID, true)
	if !p.ShouldReadChannel(guildID, vc2) {
		t.Fatal("expected VC chat enabled when auto_read_text_in_voice=true")
	}

	// 6. Forced move to Stage channel auto-leaves immediately.
	p.HandleVoiceStateUpdate(discord.VoiceState{GuildID: guildID, UserID: botID, ChannelID: &vcStage}, true)
	<-conn.closeCh
	if _, _, ok := p.MonitoredChannels(guildID); ok {
		t.Fatal("expected auto-leave when moved to Stage channel")
	}

	// 7. Skip cancels in-flight synthesis immediately.
	bs := &blockingSynth{
		started:   make(chan struct{}, 1),
		cancelled: make(chan struct{}),
	}
	pSkip := NewPipeline(bs, nil)
	conn2 := &fakeVoiceConn{openCh: make(chan snowflake.ID, 4), closeCh: make(chan struct{}, 4)}
	pSkip.SetVoiceManager(&fakeVoiceMgr{conn: conn2}, botID)
	rSkip := make(chan error, 1)
	_ = pSkip.Join(ctx, guildID, vc1, tc1, map[snowflake.ID]struct{}{500: {}}, func(err error) { rSkip <- err })
	<-conn2.openCh
	<-rSkip
	if _, err := pSkip.EnqueueText(guildID, tc1, "テスト読み上げ", 3, 1.0, 100, 90); err != nil {
		t.Fatalf("EnqueueText: %v", err)
	}
	<-bs.started
	if !pSkip.Skip(guildID) {
		t.Fatal("expected Skip to return true")
	}
	select {
	case <-bs.cancelled:
	case <-time.After(time.Second):
		t.Fatal("expected /skip to cancel in-flight Synthesize immediately")
	}
	pSkip.Shutdown(context.Background())
}

func TestWakeupGateDecoupledCallerCancelAndSynthesis503Recovery(t *testing.T) {
	var versionCalls atomic.Int32
	var synthMode atomic.Int32
	wav := makeTestWAV48kStereo(64)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			n := versionCalls.Add(1)
			if n == 1 {
				time.Sleep(40 * time.Millisecond)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`"0.25.1"`))
		case "/audio_query":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"speedScale":1.0}`))
		case "/synthesis":
			if synthMode.CompareAndSwap(1, 0) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("sleeping"))
				return
			}
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wav)
		}
	}))
	defer srv.Close()

	gate := NewWakeupGate(srv.URL, nil, WithWakeupBackoff(5*time.Millisecond, 10*time.Millisecond, time.Second))
	ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel1()
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()

	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)
	go func() { errCh1 <- gate.EnsureAwake(ctx1) }()
	go func() { errCh2 <- gate.EnsureAwake(ctx2) }()

	if err1 := <-errCh1; !errors.Is(err1, context.DeadlineExceeded) {
		t.Fatalf("expected caller 1 deadline exceeded, got %v", err1)
	}
	if err2 := <-errCh2; err2 != nil {
		t.Fatalf("expected caller 2 to succeed despite caller 1 cancellation, got %v", err2)
	}

	// /synthesis 503 marks possibly sleeping and recovers automatically.
	vv := NewVoicevoxClient(srv.URL, gate, nil, nil, WithOpusEncoder(&fakeOpusEncoder{}))
	synthMode.Store(1)
	if _, _, err := vv.Synthesize(context.Background(), "テスト", 3, 1.0, 100); err != nil {
		t.Fatalf("expected /synthesis 503 recovery, got %v", err)
	}
}

func TestWakeupGateRefCountCancelsWhenAllWaitersLeave(t *testing.T) {
	var blocking atomic.Bool
	blocking.Store(true)
	var versionAttempts atomic.Int32
	probeStarted := make(chan struct{}, 4)
	probeCanceled := make(chan struct{})
	var closeCancelOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		versionAttempts.Add(1)
		if blocking.Load() {
			select {
			case probeStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			closeCancelOnce.Do(func() {
				close(probeCanceled)
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`"0.25.1"`))
	}))
	defer srv.Close()

	gate := NewWakeupGate(srv.URL, nil, WithWakeupBackoff(5*time.Millisecond, 10*time.Millisecond, 5*time.Second))

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)
	go func() { errCh1 <- gate.EnsureAwake(ctx1) }()
	go func() { errCh2 <- gate.EnsureAwake(ctx2) }()

	// Wait until the shared /version probe is actively blocking.
	<-probeStarted

	// 1. Cancel caller 1 -> caller 2 keeps the shared probe alive!
	cancel1()
	if err1 := <-errCh1; !errors.Is(err1, context.Canceled) {
		t.Fatalf("expected caller 1 context.Canceled, got %v", err1)
	}
	select {
	case <-probeCanceled:
		t.Fatal("shared probe must NOT cancel while caller 2 is still waiting")
	case <-time.After(30 * time.Millisecond):
	}

	// 2. Cancel caller 2 (last waiter leaves) -> shared probe cancels immediately!
	cancel2()
	if err2 := <-errCh2; !errors.Is(err2, context.Canceled) {
		t.Fatalf("expected caller 2 context.Canceled, got %v", err2)
	}
	select {
	case <-probeCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected shared probeCtx cancelled promptly when all waiters left")
	}

	// Wait briefly to verify no stray backoff retries occur after cancellation.
	attemptsAfterCancel := versionAttempts.Load()
	time.Sleep(30 * time.Millisecond)
	if versionAttempts.Load() != attemptsAfterCancel {
		t.Fatalf("expected no further /version retries after all waiters left (%d -> %d)", attemptsAfterCancel, versionAttempts.Load())
	}

	// 3. Subsequent caller starts a fresh flight and succeeds.
	blocking.Store(false)
	ctx3, cancel3 := context.WithTimeout(context.Background(), time.Second)
	defer cancel3()
	if err := gate.EnsureAwake(ctx3); err != nil {
		t.Fatalf("expected fresh flight to succeed, got %v", err)
	}
}
