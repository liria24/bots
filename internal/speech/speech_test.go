package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	openCh  chan snowflake.ID
	closeCh chan struct{}
}

func (f *fakeVoiceConn) Open(_ context.Context, channelID snowflake.ID, _, _ bool) error {
	f.openCh <- channelID
	return nil
}

func (f *fakeVoiceConn) Close(_ context.Context) {
	f.closeCh <- struct{}{}
}

type fakeVoiceMgr struct {
	conn *fakeVoiceConn
}

func (m *fakeVoiceMgr) CreateConn(_ snowflake.ID) voice.Conn { return m.conn }
func (m *fakeVoiceMgr) GetConn(_ snowflake.ID) voice.Conn    { return m.conn }
func (m *fakeVoiceMgr) Close(_ context.Context)              {}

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
	blob1, hit1, err := vv.Synthesize(ctx, "こんにちは", 3, 1.0)
	if err != nil || hit1 || len(blob1) == 0 {
		t.Fatalf("expected cold miss synthesis success, got hit=%v len=%d err=%v", hit1, len(blob1), err)
	}
	if versionCalls.Load() != 3 {
		t.Fatalf("expected 3 /version probes, got %d", versionCalls.Load())
	}
	if !queryVerified.Load() {
		t.Fatal("expected /synthesis request to carry outputSamplingRate:48000 and outputStereo:true")
	}

	// Second call with identical text+style+speed MUST hit tts_cache.db WITHOUT touching VOICEVOX!
	callsBeforeHit := versionCalls.Load()
	blob2, hit2, err := vv.Synthesize(ctx, "こんにちは", 3, 1.0)
	if err != nil || !hit2 || !bytes.Equal(blob1, blob2) {
		t.Fatalf("expected cache hit with matching blob, got hit=%v err=%v", hit2, err)
	}
	if versionCalls.Load() != callsBeforeHit {
		t.Fatal("cache hit must not wake VOICEVOX")
	}

	// Disallowed style ID must error immediately.
	if _, _, err := vv.Synthesize(ctx, "だめ", 22, 1.0); !errors.Is(err, ErrUnsupportedStyle) {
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
	if _, hit, err := vv.Synthesize(ctx, "はじめまして", 3, 1.0); err != nil || hit {
		t.Fatalf("first synthesis failed: hit=%v err=%v", hit, err)
	}
	if versionCalls.Load() != 1 || queryCalls.Load() != 1 {
		t.Fatalf("after 1st call: version=%d query=%d, want 1/1", versionCalls.Load(), queryCalls.Load())
	}

	// 2. Cache-miss synthesis within 5m TTL skips GET /version.
	nowOffsetNs.Store(int64(2 * time.Minute))
	if _, hit, err := vv.Synthesize(ctx, "こんにちは", 3, 1.0); err != nil || hit {
		t.Fatalf("second synthesis failed: hit=%v err=%v", hit, err)
	}
	if versionCalls.Load() != 1 || queryCalls.Load() != 2 {
		t.Fatalf("within TTL: version=%d query=%d, want 1/2", versionCalls.Load(), queryCalls.Load())
	}

	// 3. After TTL expires (>= 5m), EnsureAwake probes GET /version again.
	nowOffsetNs.Store(int64(8 * time.Minute))
	if _, hit, err := vv.Synthesize(ctx, "こんばんは", 3, 1.0); err != nil || hit {
		t.Fatalf("third synthesis failed: hit=%v err=%v", hit, err)
	}
	if versionCalls.Load() != 2 || queryCalls.Load() != 3 {
		t.Fatalf("after TTL expiry: version=%d query=%d, want 2/3", versionCalls.Load(), queryCalls.Load())
	}

	// 4. Container sleeps early within TTL -> /audio_query 503 triggers MarkPossiblySleeping + EnsureAwake + retry once.
	nowOffsetNs.Store(int64(9 * time.Minute))
	queryMode.Store(1)
	if _, hit, err := vv.Synthesize(ctx, "おやすみ", 3, 1.0); err != nil || hit {
		t.Fatalf("fourth synthesis retry failed: hit=%v err=%v", hit, err)
	}
	if versionCalls.Load() != 3 || queryCalls.Load() != 5 {
		t.Fatalf("after 503 recovery: version=%d query=%d, want 3/5", versionCalls.Load(), queryCalls.Load())
	}

	// 5. Non-retryable 400 error does NOT trigger wakeup probe or retry.
	queryMode.Store(2)
	if _, _, err := vv.Synthesize(ctx, "エラー", 3, 1.0); err == nil {
		t.Fatal("expected error on 400 Bad Request")
	}
	if versionCalls.Load() != 3 || queryCalls.Load() != 6 {
		t.Fatalf("after non-retryable 400: version=%d query=%d, want 3/6", versionCalls.Load(), queryCalls.Load())
	}
}
