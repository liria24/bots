package speech

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
	"github.com/gorilla/websocket"
)

const (
	// silenceFlushGrace waits for disgo's defaultAudioSender to emit 5x 20ms Opus silence frames
	// (0xF8, 0xFF, 0xFE) and SpeakingFlagNone before attaching the next utterance provider.
	silenceFlushGrace = 160 * time.Millisecond

	// voiceCloseTimeout bounds waiting for worker shutdown and closing voice.Conn on disconnect.
	voiceCloseTimeout = 3 * time.Second

	// defaultDisconnectAckWait bounds waiting for Discord to echo VOICE_STATE_UPDATE(channel_id=nil)
	// before sending a fresh join during voice session recovery.
	defaultDisconnectAckWait = 1500 * time.Millisecond

	// defaultSwitchAckWait bounds waiting for disconnect ACK during VC switches, forced moves, and retries.
	defaultSwitchAckWait = 400 * time.Millisecond
)

// utteranceOpusProvider reads 4-byte little-endian length-prefixed Opus frames directly
// from opusBlob without allocating bytes.Reader or voice.OpusReader.
// Always returns plain io.EOF on normal completion or skip so disgo's defaultAudioSender
// emits 5 Opus silence frames and SpeakingFlagNone cleanly without log spam.
type utteranceOpusProvider struct {
	data     []byte
	offset   int
	done     chan struct{}
	doneOnce sync.Once
	skipped  atomic.Bool
}

func newUtteranceOpusProvider(opusBlob []byte) *utteranceOpusProvider {
	return &utteranceOpusProvider{
		data: opusBlob,
		done: make(chan struct{}),
	}
}

func (p *utteranceOpusProvider) ProvideOpusFrame() ([]byte, error) {
	if p.skipped.Load() {
		p.markDone()
		return nil, io.EOF
	}
	if p.offset >= len(p.data) {
		p.markDone()
		return nil, io.EOF
	}
	if p.offset+4 > len(p.data) {
		p.markDone()
		return nil, io.ErrUnexpectedEOF
	}
	pktLen := int(binary.LittleEndian.Uint32(p.data[p.offset : p.offset+4]))
	p.offset += 4
	if pktLen <= 0 || pktLen > maxOpusPacketBytes || p.offset+pktLen > len(p.data) {
		p.markDone()
		return nil, io.ErrUnexpectedEOF
	}
	frame := p.data[p.offset : p.offset+pktLen]
	p.offset += pktLen
	return frame, nil
}

func (p *utteranceOpusProvider) Close() {
	p.skipped.Store(true)
	p.markDone()
}

func (p *utteranceOpusProvider) Skip() {
	p.skipped.Store(true)
}

func (p *utteranceOpusProvider) Done() <-chan struct{} {
	return p.done
}

func (p *utteranceOpusProvider) markDone() {
	p.doneOnce.Do(func() {
		close(p.done)
	})
}

// sessionOpusProvider is registered once per voice.Conn and swaps active utteranceOpusProvider
// instances lock-free without tearing down or recreating disgo's audioSender goroutine between chunks.
type sessionOpusProvider struct {
	closed  atomic.Bool
	current atomic.Pointer[utteranceOpusProvider]
}

func newSessionOpusProvider() *sessionOpusProvider {
	return &sessionOpusProvider{}
}

func (s *sessionOpusProvider) ProvideOpusFrame() ([]byte, error) {
	if s.closed.Load() {
		return nil, io.EOF
	}
	cur := s.current.Load()
	if cur == nil {
		return nil, io.EOF
	}
	frame, err := cur.ProvideOpusFrame()
	if err != nil {
		// Always detach errored utterances (including malformed frames) to avoid 50 Hz error loops.
		s.current.CompareAndSwap(cur, nil)
		return nil, io.EOF
	}
	return frame, nil
}

func (s *sessionOpusProvider) SetUtterance(prov *utteranceOpusProvider) {
	if s.closed.Load() {
		if prov != nil {
			prov.Close()
		}
		return
	}
	old := s.current.Swap(prov)
	if s.closed.Load() && prov != nil && s.current.CompareAndSwap(prov, nil) {
		prov.Skip()
		prov.Close()
	}
	if old != nil {
		old.Skip()
		old.Close()
	}
}

func (s *sessionOpusProvider) SkipCurrent() {
	if cur := s.current.Load(); cur != nil {
		cur.Skip()
	}
}

func (s *sessionOpusProvider) Close() {
	s.closed.Store(true)
	if cur := s.current.Swap(nil); cur != nil {
		cur.Skip()
		cur.Close()
	}
}

// VoiceManager abstracts disgo voice.Manager for pipeline tests and runtime.
type VoiceManager interface {
	CreateConn(guildID snowflake.ID) voice.Conn
	GetConn(guildID snowflake.ID) voice.Conn
	Close(ctx context.Context)
}

// VoiceChannelInspector inspects live Discord channel types and VC member occupancy.
type VoiceChannelInspector interface {
	IsStageChannel(channelID snowflake.ID) bool
	NonBotMemberCount(guildID, channelID snowflake.ID) (int, bool)
}

// VoiceMemberInspector optionally extends VoiceChannelInspector with exact per-user VC checks.
type VoiceMemberInspector interface {
	IsMemberInChannel(guildID, channelID, userID snowflake.ID) (inChannel bool, known bool)
}

type guildSession struct {
	guildID        snowflake.ID
	voiceChannelID snowflake.ID
	textChannelID  snowflake.ID
	autoReadVCChat bool
	moving         bool
	moveGen        uint64
	queue          *GuildQueue
	ctx            context.Context
	cancel         context.CancelFunc

	// Fallback membership map when VoiceChannelInspector is unavailable (e.g. unit tests).
	vcMembers map[snowflake.ID]map[snowflake.ID]struct{}

	skipGen    atomic.Uint64
	workerOnce sync.Once
	connOpMu   sync.Mutex // serializes async open/move/close transitions on this session

	mu              sync.Mutex
	conn            voice.Conn
	stream          *sessionOpusProvider
	workerDone      chan struct{}
	synthCancel     context.CancelFunc
	moveCancel      context.CancelFunc
	disconnectAckCh chan struct{}
	voiceEndpoint   string
	voiceToken      string
}

func (s *guildSession) setMoveCancel(cancel context.CancelFunc) {
	s.mu.Lock()
	old := s.moveCancel
	s.moveCancel = cancel
	s.mu.Unlock()
	if old != nil {
		old()
	}
}

func (s *guildSession) getWorkerDone() <-chan struct{} {
	s.mu.Lock()
	ch := s.workerDone
	s.mu.Unlock()
	return ch
}

func (s *guildSession) setWorkerDone(ch chan struct{}) {
	s.mu.Lock()
	s.workerDone = ch
	s.mu.Unlock()
}

func (s *guildSession) getConn() voice.Conn {
	s.mu.Lock()
	c := s.conn
	s.mu.Unlock()
	return c
}

func (s *guildSession) setConn(c voice.Conn) {
	s.mu.Lock()
	s.conn = c
	s.mu.Unlock()
}

func (s *guildSession) takeConn() voice.Conn {
	s.mu.Lock()
	c := s.conn
	s.conn = nil
	s.mu.Unlock()
	return c
}

func (s *guildSession) takeIfConn(target voice.Conn) bool {
	s.mu.Lock()
	if s.conn == target {
		s.conn = nil
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()
	return false
}

func (s *guildSession) getStream() *sessionOpusProvider {
	s.mu.Lock()
	st := s.stream
	s.mu.Unlock()
	return st
}

func (s *guildSession) setStream(st *sessionOpusProvider) {
	s.mu.Lock()
	old := s.stream
	s.stream = st
	s.mu.Unlock()
	if old != nil && old != st {
		old.Close()
	}
}

// SessionSnapshot captures the persistent coordinates of an active guild VC session.
type SessionSnapshot struct {
	GuildID        snowflake.ID
	VoiceChannelID snowflake.ID
	TextChannelID  snowflake.ID
}

// Pipeline orchestrates per-guild voice connections, async VC opening, bounded FIFO playback,
// empty-VC auto-disconnect, forced VC move tracking, and zero-session unload callbacks.
type Pipeline struct {
	synth             Synthesizer
	logger            *slog.Logger
	silenceFn         func() time.Duration
	playbackTimeoutFn func(opusBlob []byte) time.Duration
	disconnectAckWait time.Duration
	switchAckWait     time.Duration
	recoverBackoffs   []time.Duration

	mgrMu     sync.RWMutex
	voiceMgr  VoiceManager
	botUserID snowflake.ID
	inspector VoiceChannelInspector

	cbMu                sync.Mutex
	mu                  sync.Mutex
	shuttingDown        bool
	sessionSeq          uint64
	sessions            map[snowflake.ID]*guildSession
	guildConnMu         map[snowflake.ID]*sync.Mutex
	guildDisconnectAck  map[snowflake.ID]chan struct{}
	onAllSessionsClosed func(ctx context.Context)
	onSessionJoined     func(guildID snowflake.ID)
	onSessionLeft       func(guildID snowflake.ID)
}

// NewPipeline creates a voice speech Pipeline.
func NewPipeline(synth Synthesizer, logger *slog.Logger) *Pipeline {
	if logger == nil {
		logger = slog.Default()
	}
	return &Pipeline{
		synth:              synth,
		logger:             logger.With(slog.String("component", "speech-pipeline")),
		silenceFn:          func() time.Duration { return silenceFlushGrace },
		playbackTimeoutFn:  defaultPlaybackTimeout,
		disconnectAckWait:  defaultDisconnectAckWait,
		switchAckWait:      defaultSwitchAckWait,
		recoverBackoffs:    []time.Duration{0, 2 * time.Second, 5 * time.Second},
		sessions:           make(map[snowflake.ID]*guildSession),
		guildConnMu:        make(map[snowflake.ID]*sync.Mutex),
		guildDisconnectAck: make(map[snowflake.ID]chan struct{}),
	}
}

func (p *Pipeline) guildConnLock(guildID snowflake.ID) *sync.Mutex {
	p.mu.Lock()
	m := p.guildConnMu[guildID]
	if m == nil {
		m = &sync.Mutex{}
		p.guildConnMu[guildID] = m
	}
	p.mu.Unlock()
	return m
}

func (p *Pipeline) signalDisconnectAckLocked(guildID snowflake.ID) {
	if ch, ok := p.guildDisconnectAck[guildID]; ok && ch != nil {
		close(ch)
		delete(p.guildDisconnectAck, guildID)
	}
}

func (p *Pipeline) closeConnAndWaitDisconnectAck(ctx context.Context, guildID snowflake.ID, conn voice.Conn, maxWait time.Duration) {
	if conn == nil {
		return
	}
	ackCh := make(chan struct{})
	p.mu.Lock()
	if prev, ok := p.guildDisconnectAck[guildID]; ok && prev != nil {
		close(prev)
	}
	p.guildDisconnectAck[guildID] = ackCh
	p.mu.Unlock()

	cCtx, cCancel := context.WithTimeout(context.Background(), voiceCloseTimeout)
	closeVoiceConn(cCtx, conn)
	cCancel()

	if maxWait > 0 {
		timer := time.NewTimer(maxWait)
		select {
		case <-ackCh:
			timer.Stop()
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}

	p.mu.Lock()
	if p.guildDisconnectAck[guildID] == ackCh {
		delete(p.guildDisconnectAck, guildID)
	}
	p.mu.Unlock()
}

func (p *Pipeline) invokeSessionJoined(guildID snowflake.ID, cb func(snowflake.ID)) {
	if cb == nil {
		return
	}
	p.cbMu.Lock()
	defer p.cbMu.Unlock()
	cb(guildID)
}

func (p *Pipeline) invokeSessionLeft(guildID snowflake.ID, cb func(snowflake.ID)) {
	if cb == nil {
		return
	}
	p.cbMu.Lock()
	defer p.cbMu.Unlock()
	cb(guildID)
}

func (p *Pipeline) invokeAllSessionsClosedIfSeq(expectedSeq uint64, cb func(context.Context)) {
	if cb == nil {
		return
	}
	p.cbMu.Lock()
	defer p.cbMu.Unlock()
	p.mu.Lock()
	stillEmpty := !p.shuttingDown && len(p.sessions) == 0 && p.sessionSeq == expectedSeq
	p.mu.Unlock()
	if !stillEmpty {
		return
	}
	uCtx, uCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer uCancel()
	cb(uCtx)
}

// SetOnAllSessionsClosed registers a hook invoked whenever active VC session count drops to 0
// during normal operation (never during Shutdown).
func (p *Pipeline) SetOnAllSessionsClosed(fn func(ctx context.Context)) {
	p.mu.Lock()
	p.onAllSessionsClosed = fn
	p.mu.Unlock()
}

// SetOnSessionJoined registers a hook invoked whenever a guild VC session is created or re-joined.
func (p *Pipeline) SetOnSessionJoined(fn func(guildID snowflake.ID)) {
	p.mu.Lock()
	p.onSessionJoined = fn
	p.mu.Unlock()
}

// SetOnSessionLeft registers a hook invoked when a guild VC session ends explicitly or automatically
// during normal operation (never when replaced by Join or during Shutdown).
func (p *Pipeline) SetOnSessionLeft(fn func(guildID snowflake.ID)) {
	p.mu.Lock()
	p.onSessionLeft = fn
	p.mu.Unlock()
}

// ActiveSessions returns a snapshot of all currently connected guild VC sessions.
func (p *Pipeline) ActiveSessions() []SessionSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]SessionSnapshot, 0, len(p.sessions))
	for _, sess := range p.sessions {
		out = append(out, SessionSnapshot{
			GuildID:        sess.guildID,
			VoiceChannelID: sess.voiceChannelID,
			TextChannelID:  sess.textChannelID,
		})
	}
	return out
}

func (p *Pipeline) isShuttingDown() bool {
	p.mu.Lock()
	sd := p.shuttingDown
	p.mu.Unlock()
	return sd
}

// SetVoiceManager binds the disgo voice.Manager and self bot user ID.
func (p *Pipeline) SetVoiceManager(mgr VoiceManager, botUserID snowflake.ID) {
	p.mgrMu.Lock()
	p.voiceMgr = mgr
	p.botUserID = botUserID
	p.mgrMu.Unlock()
}

// SetInspector binds a live Discord cache inspector for accurate Stage & occupancy checks.
func (p *Pipeline) SetInspector(ins VoiceChannelInspector) {
	p.mgrMu.Lock()
	p.inspector = ins
	p.mgrMu.Unlock()
}

func (p *Pipeline) getVoiceManager() (VoiceManager, snowflake.ID) {
	p.mgrMu.RLock()
	mgr, uid := p.voiceMgr, p.botUserID
	p.mgrMu.RUnlock()
	return mgr, uid
}

func (p *Pipeline) getInspector() VoiceChannelInspector {
	p.mgrMu.RLock()
	ins := p.inspector
	p.mgrMu.RUnlock()
	return ins
}

// ShouldMonitorChannel reports whether targetChID should be read/prewarmed for a session.
// When autoReadTextInVoice is true, the connected VC's built-in Text-in-Voice channel is also monitored.
func ShouldMonitorChannel(vcID, textChID, targetChID snowflake.ID, autoReadTextInVoice bool) bool {
	if targetChID == 0 {
		return false
	}
	if targetChID == textChID {
		return true
	}
	return autoReadTextInVoice && vcID != 0 && targetChID == vcID
}

// ActiveSessionCount returns the total number of guilds with an active VC session.
func (p *Pipeline) ActiveSessionCount() int {
	p.mu.Lock()
	n := len(p.sessions)
	p.mu.Unlock()
	return n
}

// IsMemberInVC reports whether userID is currently tracked inside the bot's active VC in guildID.
func (p *Pipeline) IsMemberInVC(guildID, userID snowflake.ID) bool {
	p.mu.Lock()
	sess, ok := p.sessions[guildID]
	var vcID snowflake.ID
	var fallbackPresent bool
	if ok {
		vcID = sess.voiceChannelID
		_, fallbackPresent = sess.vcMembers[vcID][userID]
	}
	p.mu.Unlock()
	if !ok {
		return false
	}
	if ins, ok := p.getInspector().(VoiceMemberInspector); ok && ins != nil {
		if inVC, known := ins.IsMemberInChannel(guildID, vcID, userID); known {
			return inVC
		}
	}
	return fallbackPresent
}

// Join initiates an asynchronous voice connection to voiceChannelID (never blocking Gateway handlers)
// and monitors textChannelID for messages to speak. Re-joining the same VC updates textChannelID
// immediately without tearing down or reopening the active voice connection.
func (p *Pipeline) Join(
	ctx context.Context,
	guildID snowflake.ID,
	voiceChannelID snowflake.ID,
	textChannelID snowflake.ID,
	initialMembers map[snowflake.ID]struct{},
	onReady func(err error),
) error {
	_, err := p.joinInternal(ctx, guildID, voiceChannelID, textChannelID, initialMembers, false, onReady)
	return err
}

// JoinIfNotConnected atomically joins voiceChannelID only when guildID has no active session.
// Returns (false, nil) if a session already exists without modifying it.
func (p *Pipeline) JoinIfNotConnected(
	ctx context.Context,
	guildID snowflake.ID,
	voiceChannelID snowflake.ID,
	textChannelID snowflake.ID,
	initialMembers map[snowflake.ID]struct{},
	onReady func(err error),
) (bool, error) {
	return p.joinInternal(ctx, guildID, voiceChannelID, textChannelID, initialMembers, true, onReady)
}

func (p *Pipeline) joinInternal(
	ctx context.Context,
	guildID snowflake.ID,
	voiceChannelID snowflake.ID,
	textChannelID snowflake.ID,
	initialMembers map[snowflake.ID]struct{},
	onlyIfNotConnected bool,
	onReady func(err error),
) (bool, error) {
	mgr, _ := p.getVoiceManager()
	if mgr == nil {
		return false, errors.New("speech: voice manager not ready")
	}

	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		return false, errors.New("speech: pipeline shutting down")
	}
	if existing, ok := p.sessions[guildID]; ok {
		if onlyIfNotConnected {
			p.mu.Unlock()
			return false, nil
		}
		if existing.voiceChannelID == voiceChannelID {
			curStream := existing.getStream()
			healthy := !existing.moving && existing.getConn() != nil && curStream != nil && !curStream.closed.Load()
			if healthy {
				existing.textChannelID = textChannelID
				if len(initialMembers) > 0 {
					m := make(map[snowflake.ID]struct{}, len(initialMembers))
					for uid := range initialMembers {
						m[uid] = struct{}{}
					}
					existing.vcMembers[voiceChannelID] = m
				}
				joinedCb := p.onSessionJoined
				p.mu.Unlock()
				p.invokeSessionJoined(guildID, joinedCb)
				if onReady != nil {
					onReady(nil)
				}
				return true, nil
			}
		}
	}

	var oldConn voice.Conn
	var oldWorkerDone <-chan struct{}
	// Replacing an existing session in the same guild MUST NOT trigger onAllSessionsClosed or onSessionLeft.
	if existing, ok := p.sessions[guildID]; ok {
		p.stopSessionLocked(guildID, existing)
		oldConn = existing.takeConn()
		oldWorkerDone = existing.getWorkerDone()
	}

	sCtx, cancel := context.WithCancel(context.Background())
	sess := &guildSession{
		guildID:        guildID,
		voiceChannelID: voiceChannelID,
		textChannelID:  textChannelID,
		autoReadVCChat: true,
		moving:         true,
		moveGen:        1,
		queue:          NewGuildQueue(MaxGuildQueueSize),
		ctx:            sCtx,
		cancel:         cancel,
		vcMembers:      make(map[snowflake.ID]map[snowflake.ID]struct{}),
	}
	if len(initialMembers) > 0 {
		m := make(map[snowflake.ID]struct{}, len(initialMembers))
		for uid := range initialMembers {
			m[uid] = struct{}{}
		}
		sess.vcMembers[voiceChannelID] = m
	}
	p.sessions[guildID] = sess
	p.sessionSeq++
	joinedCb := p.onSessionJoined
	switchWait := p.switchAckWait
	if switchWait <= 0 {
		switchWait = defaultSwitchAckWait
	}
	p.mu.Unlock()

	p.invokeSessionJoined(guildID, joinedCb)

	// CRITICAL: conn.Close / conn.Open MUST run asynchronously outside Gateway event listener threads.
	go func() {
		gMu := p.guildConnLock(guildID)
		gMu.Lock()
		defer gMu.Unlock()

		if oldConn != nil {
			cCtx, cCancel := context.WithTimeout(sCtx, voiceCloseTimeout)
			waitWorkerDone(cCtx, oldWorkerDone)
			cCancel()
			p.closeConnAndWaitDisconnectAck(sCtx, guildID, oldConn, switchWait)
		}

		p.mu.Lock()
		if cur, ok := p.sessions[guildID]; !ok || cur != sess || cur.moveGen != 1 {
			p.mu.Unlock()
			return
		}
		conn := mgr.CreateConn(guildID)
		sess.setConn(conn)
		p.mu.Unlock()

		// Derive openCtx from session-scoped sCtx so replacing/leaving cancels stale conn.Open immediately.
		openCtx, openCancel := context.WithTimeout(sCtx, 15*time.Second)
		if ctx != nil && ctx.Done() != nil {
			stop := context.AfterFunc(ctx, openCancel)
			defer stop()
		}
		defer openCancel()

		if err := conn.Open(openCtx, voiceChannelID, false, true); err != nil {
			p.logger.Error("failed to open voice connection",
				slog.String("guild_id", guildID.String()),
				slog.String("channel_id", voiceChannelID.String()),
				slog.Any("err", err),
			)
			// Only tear down if this initial join generation is still active; otherwise release conn if unclaimed.
			if !p.leaveSessionIfGen(guildID, sess, 1) && sess.takeIfConn(conn) {
				cCtx, cCancel := context.WithTimeout(context.Background(), voiceCloseTimeout)
				closeVoiceConn(cCtx, conn)
				cCancel()
			}
			if onReady != nil {
				onReady(err)
			}
			return
		}

		p.mu.Lock()
		if cur, ok := p.sessions[guildID]; !ok || cur != sess || cur.moveGen != 1 {
			p.mu.Unlock()
			if sess.takeIfConn(conn) {
				cCtx, cCancel := context.WithTimeout(context.Background(), voiceCloseTimeout)
				closeVoiceConn(cCtx, conn)
				cCancel()
			}
			return
		}
		sess.moving = false
		stream := newSessionOpusProvider()
		sess.setStream(stream)
		p.ensureWorkerStartedLocked(sess)
		p.mu.Unlock()

		conn.SetOpusFrameProvider(stream)
		if onReady != nil {
			onReady(nil)
		}
	}()

	return true, nil
}

// SetAutoReadVCChat updates whether Text-in-Voice messages inside the connected VC are auto-read.
func (p *Pipeline) SetAutoReadVCChat(guildID snowflake.ID, enabled bool) {
	p.mu.Lock()
	if sess, ok := p.sessions[guildID]; ok {
		sess.autoReadVCChat = enabled
	}
	p.mu.Unlock()
}

// ShouldReadChannel reports whether messages posted in channelID should be spoken for guildID.
func (p *Pipeline) ShouldReadChannel(guildID, channelID snowflake.ID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	sess, ok := p.sessions[guildID]
	if !ok {
		return false
	}
	return ShouldMonitorChannel(sess.voiceChannelID, sess.textChannelID, channelID, sess.autoReadVCChat)
}

func (p *Pipeline) notifyAllSessionsClosedAsync(cb func(ctx context.Context)) {
	if cb == nil {
		return
	}
	go func() {
		if p.isShuttingDown() || p.ActiveSessionCount() != 0 {
			return
		}
		uCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cb(uCtx)
	}()
}

// Leave disconnects the bot from guildID's VC and clears queued utterances asynchronously.
func (p *Pipeline) Leave(_ context.Context, guildID snowflake.ID) bool {
	p.mu.Lock()
	sess, ok := p.sessions[guildID]
	var becameEmpty bool
	var seq uint64
	var cb func(context.Context)
	var leftCb func(snowflake.ID)
	if ok {
		p.stopSessionLocked(guildID, sess)
		becameEmpty = !p.shuttingDown && len(p.sessions) == 0
		seq = p.sessionSeq
		cb = p.onAllSessionsClosed
		if !p.shuttingDown {
			leftCb = p.onSessionLeft
		}
	}
	p.mu.Unlock()
	if !ok {
		return false
	}

	p.invokeSessionLeft(guildID, leftCb)
	p.closeConnAndMaybeNotifyEmpty(guildID, sess.takeConn(), sess.getWorkerDone(), becameEmpty, seq, cb)
	return true
}

func (p *Pipeline) leaveSession(guildID snowflake.ID, target *guildSession) bool {
	p.mu.Lock()
	cur, ok := p.sessions[guildID]
	if !ok || cur != target {
		p.mu.Unlock()
		return false
	}
	p.stopSessionLocked(guildID, cur)
	becameEmpty := !p.shuttingDown && len(p.sessions) == 0
	seq := p.sessionSeq
	cb := p.onAllSessionsClosed
	var leftCb func(snowflake.ID)
	if !p.shuttingDown {
		leftCb = p.onSessionLeft
	}
	p.mu.Unlock()

	p.invokeSessionLeft(guildID, leftCb)
	p.closeConnAndMaybeNotifyEmpty(guildID, cur.takeConn(), cur.getWorkerDone(), becameEmpty, seq, cb)
	return true
}

func (p *Pipeline) leaveSessionIfGen(guildID snowflake.ID, target *guildSession, gen uint64) bool {
	p.mu.Lock()
	cur, ok := p.sessions[guildID]
	if !ok || cur != target || cur.moveGen != gen {
		p.mu.Unlock()
		return false
	}
	p.stopSessionLocked(guildID, cur)
	becameEmpty := !p.shuttingDown && len(p.sessions) == 0
	seq := p.sessionSeq
	cb := p.onAllSessionsClosed
	var leftCb func(snowflake.ID)
	if !p.shuttingDown {
		leftCb = p.onSessionLeft
	}
	p.mu.Unlock()

	p.invokeSessionLeft(guildID, leftCb)
	p.closeConnAndMaybeNotifyEmpty(guildID, cur.takeConn(), cur.getWorkerDone(), becameEmpty, seq, cb)
	return true
}

func (p *Pipeline) stopSessionLocked(guildID snowflake.ID, sess *guildSession) {
	delete(p.sessions, guildID)
	p.sessionSeq++
	sess.skipGen.Add(1)
	sess.cancel()
	sess.queue.Clear()

	sess.mu.Lock()
	cancelSynth := sess.synthCancel
	sess.synthCancel = nil
	cancelMove := sess.moveCancel
	sess.moveCancel = nil
	stream := sess.stream
	sess.stream = nil
	sess.disconnectAckCh = nil
	sess.mu.Unlock()

	if cancelMove != nil {
		cancelMove()
	}
	if cancelSynth != nil {
		cancelSynth()
	}
	if stream != nil {
		stream.Close()
	}
}

// EnqueueText sanitizes raw message content, applies compiled dictionary rules, chunks (<=100 runes,
// capped at DefaultMaxMessageChunks), and queues one message task if guildID is monitoring textChannelID.
func (p *Pipeline) EnqueueText(
	guildID snowflake.ID,
	textChannelID snowflake.ID,
	rawText string,
	req SynthesisRequest,
	dictRules []DictRule,
	maxChunkRunes int,
	autoReadTextInVoice bool,
) (int, error) {
	p.mu.Lock()
	sess, ok := p.sessions[guildID]
	var vcID, monitoredCh snowflake.ID
	if ok {
		vcID = sess.voiceChannelID
		monitoredCh = sess.textChannelID
	}
	p.mu.Unlock()

	if !ok || !ShouldMonitorChannel(vcID, monitoredCh, textChannelID, autoReadTextInVoice) {
		return 0, nil
	}

	chunks := CapMessageChunks(ChunkTextWithRules(rawText, dictRules, maxChunkRunes), DefaultMaxMessageChunks)
	if len(chunks) == 0 {
		return 0, nil
	}

	baseReq := NormalizeRequest(req)
	if err := sess.queue.Push(UtteranceTask{
		Request: baseReq,
		Chunks:  chunks,
	}); err != nil {
		return 0, err
	}
	return len(chunks), nil
}

// SkipCurrent aborts only the currently playing/synthesizing message for guildID while leaving queued messages intact.
func (p *Pipeline) SkipCurrent(guildID snowflake.ID) bool {
	p.mu.Lock()
	sess, ok := p.sessions[guildID]
	p.mu.Unlock()
	if !ok {
		return false
	}
	sess.skipGen.Add(1)
	sess.mu.Lock()
	cancelSynth := sess.synthCancel
	stream := sess.stream
	sess.mu.Unlock()
	if cancelSynth != nil {
		cancelSynth()
	}
	if stream != nil {
		stream.SkipCurrent()
	}
	return true
}

// Skip aborts any in-flight synthesis or Opus playback and clears pending queue entries for guildID.
func (p *Pipeline) Skip(guildID snowflake.ID) bool {
	p.mu.Lock()
	sess, ok := p.sessions[guildID]
	p.mu.Unlock()
	if !ok {
		return false
	}
	sess.skipGen.Add(1)
	sess.queue.Clear()
	sess.mu.Lock()
	cancelSynth := sess.synthCancel
	stream := sess.stream
	sess.mu.Unlock()
	if cancelSynth != nil {
		cancelSynth()
	}
	if stream != nil {
		stream.SkipCurrent()
	}
	return true
}

// MonitoredChannels returns (voiceChannelID, textChannelID, connected) for guildID.
func (p *Pipeline) MonitoredChannels(guildID snowflake.ID) (snowflake.ID, snowflake.ID, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sess, ok := p.sessions[guildID]
	if !ok {
		return 0, 0, false
	}
	return sess.voiceChannelID, sess.textChannelID, true
}

// HandleVoiceStateUpdate maintains non-bot VC membership counts (auto-leaving empty VCs)
// and handles admin drag-moves cleanly while ignoring transient self-disconnect events
// emitted when closing the previous voice.Conn during a channel switch.
func (p *Pipeline) HandleVoiceStateUpdate(vs discord.VoiceState, isBot bool) {
	_, botID := p.getVoiceManager()
	if botID == 0 {
		return
	}
	inspector := p.getInspector()

	p.mu.Lock()
	if vs.UserID == botID && (vs.ChannelID == nil || *vs.ChannelID == 0) {
		p.signalDisconnectAckLocked(vs.GuildID)
	}
	sess, ok := p.sessions[vs.GuildID]
	if !ok {
		p.mu.Unlock()
		return
	}

	// Case 1: Update for the TTS bot itself.
	if vs.UserID == botID {
		if vs.ChannelID == nil || *vs.ChannelID == 0 {
			if sess.moving {
				sess.mu.Lock()
				if sess.disconnectAckCh != nil {
					close(sess.disconnectAckCh)
					sess.disconnectAckCh = nil
				}
				sess.mu.Unlock()
				// Ignore transient ChannelID=nil emitted by oldConn.Close during a Join/Move/Recover transition.
				p.mu.Unlock()
				return
			}
			// Guard against out-of-order async VOICE_STATE_UPDATE(nil) arriving after a fresh rejoin.
			if vmi, ok := inspector.(VoiceMemberInspector); ok && vmi != nil {
				vcID := sess.voiceChannelID
				moveGen := sess.moveGen
				p.mu.Unlock()
				inVC, known := vmi.IsMemberInChannel(vs.GuildID, vcID, botID)
				if known && inVC {
					p.logger.Debug("ignoring stale async self-disconnect event; bot is present in VC",
						slog.String("guild_id", vs.GuildID.String()),
						slog.String("channel_id", vcID.String()),
					)
					return
				}
				p.mu.Lock()
				cur, exists := p.sessions[vs.GuildID]
				if !exists || cur != sess || cur.moving || cur.moveGen != moveGen {
					p.mu.Unlock()
					return
				}
			}
			// Disconnected externally -> tear down cleanly.
			p.stopSessionLocked(vs.GuildID, sess)
			becameEmpty := !p.shuttingDown && len(p.sessions) == 0
			seq := p.sessionSeq
			cb := p.onAllSessionsClosed
			var leftCb func(snowflake.ID)
			if !p.shuttingDown {
				leftCb = p.onSessionLeft
			}
			p.mu.Unlock()
			p.invokeSessionLeft(vs.GuildID, leftCb)
			p.closeConnAndMaybeNotifyEmpty(vs.GuildID, sess.takeConn(), sess.getWorkerDone(), becameEmpty, seq, cb)
			return
		}

		if *vs.ChannelID != sess.voiceChannelID {
			newVC := *vs.ChannelID
			oldVC := sess.voiceChannelID
			moveGen := sess.moveGen
			if inspector != nil {
				p.mu.Unlock()
				isStage := inspector.IsStageChannel(newVC)
				destCount, destKnown := inspector.NonBotMemberCount(vs.GuildID, newVC)
				p.mu.Lock()

				cur, ok := p.sessions[vs.GuildID]
				if !ok || cur != sess || cur.voiceChannelID != oldVC || cur.moveGen != moveGen {
					p.mu.Unlock()
					return
				}
				if isStage {
					p.stopSessionLocked(vs.GuildID, sess)
					becameEmpty := !p.shuttingDown && len(p.sessions) == 0
					seq := p.sessionSeq
					cb := p.onAllSessionsClosed
					var leftCb func(snowflake.ID)
					if !p.shuttingDown {
						leftCb = p.onSessionLeft
					}
					p.mu.Unlock()
					p.logger.Info("auto-leaving stage channel after forced move",
						slog.String("guild_id", vs.GuildID.String()),
						slog.String("channel_id", newVC.String()),
					)
					p.invokeSessionLeft(vs.GuildID, leftCb)
					p.closeConnAndMaybeNotifyEmpty(vs.GuildID, sess.takeConn(), sess.getWorkerDone(), becameEmpty, seq, cb)
					return
				}
				if destKnown && destCount == 0 {
					p.stopSessionLocked(vs.GuildID, sess)
					becameEmpty := !p.shuttingDown && len(p.sessions) == 0
					seq := p.sessionSeq
					cb := p.onAllSessionsClosed
					var leftCb func(snowflake.ID)
					if !p.shuttingDown {
						leftCb = p.onSessionLeft
					}
					p.mu.Unlock()
					p.logger.Info("auto-leaving empty destination VC after forced move",
						slog.String("guild_id", vs.GuildID.String()),
						slog.String("channel_id", newVC.String()),
					)
					p.invokeSessionLeft(vs.GuildID, leftCb)
					p.closeConnAndMaybeNotifyEmpty(vs.GuildID, sess.takeConn(), sess.getWorkerDone(), becameEmpty, seq, cb)
					return
				}
			}

			mgr, _ := p.getVoiceManager()
			if mgr == nil {
				p.logger.Warn("cannot follow forced VC move: voice manager not ready",
					slog.String("guild_id", vs.GuildID.String()),
					slog.String("new_vc", newVC.String()),
				)
				p.mu.Unlock()
				return
			}

			// Bot was force-moved by an admin to a new VC.
			sess.voiceChannelID = newVC
			if sess.textChannelID == oldVC && sess.autoReadVCChat {
				sess.textChannelID = newVC
			}
			sess.moving = true
			sess.moveGen++
			myGen := sess.moveGen
			moveCtx, moveCancel := context.WithCancel(sess.ctx)
			sess.setMoveCancel(moveCancel)
			switchWait := p.switchAckWait
			if switchWait <= 0 {
				switchWait = defaultSwitchAckWait
			}
			p.mu.Unlock()

			go func() {
				defer moveCancel()
				gMu := p.guildConnLock(vs.GuildID)
				gMu.Lock()
				defer gMu.Unlock()

				p.mu.Lock()
				cur, ok := p.sessions[vs.GuildID]
				if !ok || cur != sess || cur.moveGen != myGen {
					p.mu.Unlock()
					return
				}
				oldConn := cur.takeConn()
				cur.setStream(nil)
				p.mu.Unlock()

				if oldConn != nil {
					p.closeConnAndWaitDisconnectAck(moveCtx, vs.GuildID, oldConn, switchWait)
				}

				p.mu.Lock()
				cur, ok = p.sessions[vs.GuildID]
				if !ok || cur != sess || cur.moveGen != myGen {
					p.mu.Unlock()
					return
				}
				newConn := mgr.CreateConn(vs.GuildID)
				cur.setConn(newConn)
				p.mu.Unlock()

				oCtx, oCancel := context.WithTimeout(moveCtx, 15*time.Second)
				err := newConn.Open(oCtx, newVC, false, true)
				oCancel()
				if err != nil {
					p.logger.Error("failed to reconnect after forced VC move",
						slog.String("guild_id", vs.GuildID.String()),
						slog.String("new_vc", newVC.String()),
						slog.Any("err", err),
					)
					if !p.leaveSessionIfGen(vs.GuildID, sess, myGen) && sess.takeIfConn(newConn) {
						nCtx, nCancel := context.WithTimeout(context.Background(), voiceCloseTimeout)
						closeVoiceConn(nCtx, newConn)
						nCancel()
					}
					return
				}

				p.mu.Lock()
				cur2, ok := p.sessions[vs.GuildID]
				if !ok || cur2 != sess || cur2.moveGen != myGen {
					p.mu.Unlock()
					if sess.takeIfConn(newConn) {
						nCtx, nCancel := context.WithTimeout(context.Background(), voiceCloseTimeout)
						closeVoiceConn(nCtx, newConn)
						nCancel()
					}
					return
				}
				cur2.moving = false
				newStream := newSessionOpusProvider()
				cur2.setStream(newStream)
				p.ensureWorkerStartedLocked(cur2)
				p.mu.Unlock()

				newConn.SetOpusFrameProvider(newStream)
				p.logger.Info("followed forced VC move",
					slog.String("guild_id", vs.GuildID.String()),
					slog.String("old_vc", oldVC.String()),
					slog.String("new_vc", newVC.String()),
				)
			}()
			return
		}
		p.mu.Unlock()
		return
	}

	// Case 2: Human/other member voice state update -> check live inspector or tracked map.
	for chID, members := range sess.vcMembers {
		delete(members, vs.UserID)
		if len(members) == 0 {
			delete(sess.vcMembers, chID)
		}
	}
	if !isBot && vs.ChannelID != nil && *vs.ChannelID != 0 {
		members := sess.vcMembers[*vs.ChannelID]
		if members == nil {
			members = make(map[snowflake.ID]struct{})
			sess.vcMembers[*vs.ChannelID] = members
		}
		members[vs.UserID] = struct{}{}
	}

	vcID := sess.voiceChannelID
	remaining := len(sess.vcMembers[vcID])
	if inspector != nil {
		p.mu.Unlock()
		cnt, known := inspector.NonBotMemberCount(vs.GuildID, vcID)
		p.mu.Lock()
		cur, ok := p.sessions[vs.GuildID]
		if !ok || cur != sess || cur.voiceChannelID != vcID {
			p.mu.Unlock()
			return
		}
		if known {
			remaining = cnt
		} else {
			remaining = len(cur.vcMembers[vcID])
		}
	}
	if remaining == 0 {
		p.stopSessionLocked(vs.GuildID, sess)
		becameEmpty := !p.shuttingDown && len(p.sessions) == 0
		seq := p.sessionSeq
		cb := p.onAllSessionsClosed
		var leftCb func(snowflake.ID)
		if !p.shuttingDown {
			leftCb = p.onSessionLeft
		}
		p.mu.Unlock()
		p.logger.Info("auto-leaving empty voice channel",
			slog.String("guild_id", vs.GuildID.String()),
			slog.String("channel_id", vcID.String()),
		)
		p.invokeSessionLeft(vs.GuildID, leftCb)
		p.closeConnAndMaybeNotifyEmpty(vs.GuildID, sess.takeConn(), sess.getWorkerDone(), becameEmpty, seq, cb)
		return
	}
	p.mu.Unlock()
}

// ShouldRecoverVoiceGatewayClose reports whether a voice gateway close error should be
// recovered by leaving and reopening a fresh voice session instead of relying on disgo's
// default same-channel reopen (which times out on Discord 4006 when already in the channel).
func ShouldRecoverVoiceGatewayClose(err error) bool {
	if err == nil ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, discord.ErrGatewayPayload) ||
		errors.Is(err, discord.ErrGatewayAlreadyConnected) {
		return false
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return voice.GatewayCloseEventCodeByCode(closeErr.Code).NewConnection
	}
	return true
}

// HandleVoiceServerUpdate detects mid-call Discord voice server migrations/failovers
// (which disgo's connImpl.tryOpenGateway ignores when no VOICE_STATE_UPDATE accompanies them)
// and triggers a clean session recovery against the new voice server.
func (p *Pipeline) HandleVoiceServerUpdate(guildID snowflake.ID, endpoint *string, token string) {
	if endpoint == nil || *endpoint == "" {
		return
	}
	ep := *endpoint
	p.mu.Lock()
	sess, ok := p.sessions[guildID]
	if !ok || p.shuttingDown {
		p.mu.Unlock()
		return
	}
	if sess.moving || sess.voiceEndpoint == "" {
		sess.voiceEndpoint = ep
		sess.voiceToken = token
		p.mu.Unlock()
		return
	}
	if sess.voiceEndpoint == ep && sess.voiceToken == token {
		p.mu.Unlock()
		return
	}
	sess.voiceEndpoint = ep
	sess.voiceToken = token
	curConn := sess.getConn()
	p.mu.Unlock()

	if curConn != nil {
		p.RecoverVoiceConn(guildID, curConn, errors.New("voice server migrated"))
	}
}

// RecoverVoiceConn intercepts a recoverable voice gateway close on failedConn and performs
// a clean leave -> wait disconnect ACK -> fresh conn.Open sequence while keeping the guild
// TTS session alive. Returns true when disgo's default handleGatewayClose must be suppressed.
func (p *Pipeline) RecoverVoiceConn(guildID snowflake.ID, failedConn voice.Conn, cause error) bool {
	if failedConn == nil {
		return false
	}

	p.mu.Lock()
	if p.shuttingDown {
		p.mu.Unlock()
		return true
	}
	sess, ok := p.sessions[guildID]
	if !ok {
		p.mu.Unlock()
		return true
	}
	if sess.getConn() != failedConn {
		p.mu.Unlock()
		return true
	}
	if sess.moving {
		p.mu.Unlock()
		return true
	}
	if !ShouldRecoverVoiceGatewayClose(cause) {
		p.mu.Unlock()
		// Guard against zombie session if main gateway dropped and VOICE_STATE_UPDATE(nil) never arrives.
		go func() {
			t := time.NewTimer(2 * time.Second)
			defer t.Stop()
			select {
			case <-sess.ctx.Done():
				return
			case <-t.C:
			}
			p.mu.Lock()
			cur, exists := p.sessions[guildID]
			if !exists || cur != sess || cur.moving || cur.getConn() != failedConn {
				p.mu.Unlock()
				return
			}
			p.mu.Unlock()
			p.logger.Warn("cleaning up zombie voice session after non-recoverable close",
				slog.String("guild_id", guildID.String()),
				slog.Any("err", cause),
			)
			p.leaveSession(guildID, sess)
		}()
		return false
	}
	if mgr, _ := p.getVoiceManager(); mgr == nil {
		p.mu.Unlock()
		return false
	}

	vcID := sess.voiceChannelID
	sess.moving = true
	sess.moveGen++
	myGen := sess.moveGen
	moveCtx, moveCancel := context.WithCancel(sess.ctx)
	sess.setMoveCancel(moveCancel)
	ackWait := p.disconnectAckWait
	if ackWait <= 0 {
		ackWait = defaultDisconnectAckWait
	}
	switchWait := p.switchAckWait
	if switchWait <= 0 {
		switchWait = defaultSwitchAckWait
	}
	backoffs := make([]time.Duration, len(p.recoverBackoffs))
	copy(backoffs, p.recoverBackoffs)
	if len(backoffs) == 0 {
		backoffs = []time.Duration{0, 2 * time.Second, 5 * time.Second}
	}
	p.mu.Unlock()

	p.logger.Warn("voice gateway closed; recovering fresh voice session",
		slog.String("guild_id", guildID.String()),
		slog.String("channel_id", vcID.String()),
		slog.Any("err", cause),
	)

	go func() {
		defer moveCancel()
		gMu := p.guildConnLock(guildID)
		gMu.Lock()
		defer gMu.Unlock()

		p.mu.Lock()
		cur, ok := p.sessions[guildID]
		if !ok || cur != sess || cur.moveGen != myGen {
			p.mu.Unlock()
			return
		}
		oldConn := cur.takeConn()
		cur.setStream(nil)
		p.mu.Unlock()

		if oldConn != nil {
			p.closeConnAndWaitDisconnectAck(moveCtx, guildID, oldConn, ackWait)
		}

		p.mu.Lock()
		cur, ok = p.sessions[guildID]
		if !ok || cur != sess || cur.moveGen != myGen {
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()

		for attempt, delay := range backoffs {
			if delay > 0 {
				t := time.NewTimer(delay)
				select {
				case <-moveCtx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
			if moveCtx.Err() != nil {
				return
			}

			p.mu.Lock()
			cur, ok = p.sessions[guildID]
			if p.shuttingDown || !ok || cur != sess || cur.moveGen != myGen {
				p.mu.Unlock()
				return
			}
			curVC := cur.voiceChannelID
			p.mu.Unlock()

			if ins := p.getInspector(); ins != nil {
				isStage := ins.IsStageChannel(curVC)
				cnt, known := ins.NonBotMemberCount(guildID, curVC)
				if isStage || (known && cnt == 0) {
					p.logger.Info("aborting voice recovery for empty or stage voice channel",
						slog.String("guild_id", guildID.String()),
						slog.String("channel_id", curVC.String()),
						slog.Bool("stage", isStage),
					)
					p.leaveSessionIfGen(guildID, sess, myGen)
					return
				}
			}

			mgr, _ := p.getVoiceManager()
			if mgr == nil {
				break
			}

			p.mu.Lock()
			cur, ok = p.sessions[guildID]
			if p.shuttingDown || !ok || cur != sess || cur.moveGen != myGen {
				p.mu.Unlock()
				return
			}
			newConn := mgr.CreateConn(guildID)
			cur.setConn(newConn)
			p.mu.Unlock()

			oCtx, oCancel := context.WithTimeout(moveCtx, 15*time.Second)
			err := newConn.Open(oCtx, curVC, false, true)
			oCancel()
			if err == nil {
				p.mu.Lock()
				cur2, ok := p.sessions[guildID]
				if p.shuttingDown || !ok || cur2 != sess || cur2.moveGen != myGen {
					p.mu.Unlock()
					if sess.takeIfConn(newConn) {
						nCtx, nCancel := context.WithTimeout(context.Background(), voiceCloseTimeout)
						closeVoiceConn(nCtx, newConn)
						nCancel()
					}
					return
				}
				cur2.moving = false
				newStream := newSessionOpusProvider()
				cur2.setStream(newStream)
				p.ensureWorkerStartedLocked(cur2)
				p.mu.Unlock()

				newConn.SetOpusFrameProvider(newStream)
				p.logger.Info("recovered voice connection with fresh session",
					slog.String("guild_id", guildID.String()),
					slog.String("channel_id", curVC.String()),
					slog.Int("attempt", attempt+1),
				)
				return
			}

			p.logger.Warn("voice recovery attempt failed",
				slog.String("guild_id", guildID.String()),
				slog.String("channel_id", curVC.String()),
				slog.Int("attempt", attempt+1),
				slog.Any("err", err),
			)
			if sess.takeIfConn(newConn) {
				p.closeConnAndWaitDisconnectAck(moveCtx, guildID, newConn, switchWait)
			}
		}

		if moveCtx.Err() == nil {
			p.logger.Error("failed to recover voice connection after retries",
				slog.String("guild_id", guildID.String()),
				slog.String("channel_id", vcID.String()),
			)
			p.leaveSessionIfGen(guildID, sess, myGen)
		}
	}()

	return true
}

// NewRecoveringConnCreateFunc wraps voice.NewConn with:
//   - reliableVoiceGateway (fixes false zombie heartbeat race, v8 seq/seq_ack resume, write deadlines, and single-flight reconnect)
//   - NewVoiceAudioSender (fixes nil cancelFunc panic, speaking retry, and silent death on transient reconnects)
//   - Pipeline.RecoverVoiceConn interception for recoverable closes such as Discord 4006.
func NewRecoveringConnCreateFunc(p *Pipeline) voice.ConnCreateFunc {
	return newRecoveringConnCreateFuncWithGateway(p, nil)
}

func newRecoveringConnCreateFuncWithGateway(p *Pipeline, baseGW voice.GatewayCreateFunc) voice.ConnCreateFunc {
	return func(guildID snowflake.ID, userID snowflake.ID, voiceStateUpdateFunc voice.StateUpdateFunc, removeConnFunc func(), opts ...voice.ConnConfigOpt) voice.Conn {
		if p == nil {
			return voice.NewConn(guildID, userID, voiceStateUpdateFunc, removeConnFunc, opts...)
		}
		var (
			mu          sync.Mutex
			createdConn voice.Conn
		)
		wrappedOpts := make([]voice.ConnConfigOpt, 0, len(opts)+2)
		wrappedOpts = append(wrappedOpts, opts...)
		wrappedOpts = append(wrappedOpts,
			voice.WithConnAudioSenderCreateFunc(NewVoiceAudioSender),
			voice.WithConnGatewayCreateFunc(
				func(daveSession godave.Session, eventHandlerFunc voice.EventHandlerFunc, closeHandlerFunc voice.CloseHandlerFunc, gwOpts ...voice.GatewayConfigOpt) voice.Gateway {
					wrappedClose := func(gw voice.Gateway, err error) {
						mu.Lock()
						c := createdConn
						mu.Unlock()
						if c != nil && p.RecoverVoiceConn(guildID, c, err) {
							return
						}
						if closeHandlerFunc != nil {
							closeHandlerFunc(gw, err)
						}
					}
					if baseGW != nil {
						return baseGW(daveSession, eventHandlerFunc, wrappedClose, gwOpts...)
					}
					return newReliableVoiceGateway(p.logger, daveSession, eventHandlerFunc, wrappedClose)
				},
			),
		)
		conn := voice.NewConn(guildID, userID, voiceStateUpdateFunc, removeConnFunc, wrappedOpts...)
		mu.Lock()
		createdConn = conn
		mu.Unlock()
		return conn
	}
}

func (p *Pipeline) ensureWorkerStartedLocked(sess *guildSession) {
	sess.workerOnce.Do(func() {
		workerDone := make(chan struct{})
		sess.setWorkerDone(workerDone)
		go func() {
			defer close(workerDone)
			p.runSessionWorker(sess.ctx, sess)
		}()
	})
}

func countOpusFrames(opusBlob []byte) int {
	offset := 0
	frames := 0
	for offset+4 <= len(opusBlob) {
		pktLen := int(binary.LittleEndian.Uint32(opusBlob[offset : offset+4]))
		offset += 4
		if pktLen <= 0 || pktLen > maxOpusPacketBytes || offset+pktLen > len(opusBlob) {
			break
		}
		offset += pktLen
		frames++
	}
	return frames
}

func defaultPlaybackTimeout(opusBlob []byte) time.Duration {
	frames := countOpusFrames(opusBlob)
	return time.Duration(frames)*voice.OpusFrameSizeMs*time.Millisecond + 15*time.Second
}

func waitWorkerDone(ctx context.Context, done <-chan struct{}) {
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// closeVoiceConn closes UDP and the voice gateway websocket before sending VOICE_STATE_UPDATE
// (channel_id=nil) via conn.Close so Discord's 1006 close cannot race disgo's reconnect loop (1006 -> 4006).
func closeVoiceConn(ctx context.Context, conn voice.Conn) {
	if conn == nil {
		return
	}
	if udp := conn.UDP(); udp != nil {
		_ = udp.Close()
	}
	if gw := conn.Gateway(); gw != nil {
		gw.Close()
	}
	conn.Close(ctx)
}

func (p *Pipeline) closeConnAndMaybeNotifyEmpty(guildID snowflake.ID, conn voice.Conn, workerDone <-chan struct{}, becameEmpty bool, expectedSeq uint64, cb func(ctx context.Context)) {
	if conn != nil {
		go func() {
			p.mu.Lock()
			switchWait := p.switchAckWait
			if switchWait <= 0 {
				switchWait = defaultSwitchAckWait
			}
			p.mu.Unlock()
			gMu := p.guildConnLock(guildID)
			gMu.Lock()
			cCtx, cancel := context.WithTimeout(context.Background(), voiceCloseTimeout)
			waitWorkerDone(cCtx, workerDone)
			cancel()
			p.closeConnAndWaitDisconnectAck(context.Background(), guildID, conn, switchWait)
			gMu.Unlock()
			if becameEmpty && cb != nil {
				p.invokeAllSessionsClosedIfSeq(expectedSeq, cb)
			}
		}()
		return
	}
	if becameEmpty && cb != nil {
		go p.invokeAllSessionsClosedIfSeq(expectedSeq, cb)
	}
}

// Shutdown disconnects all active voice sessions gracefully without firing onAllSessionsClosed
// or onSessionLeft so callers can persist active sessions and stop subprocesses in strict order.
func (p *Pipeline) Shutdown(ctx context.Context) {
	p.mu.Lock()
	p.shuttingDown = true
	sessions := make([]*guildSession, 0, len(p.sessions))
	for gid, sess := range p.sessions {
		p.stopSessionLocked(gid, sess)
		sessions = append(sessions, sess)
	}
	p.mu.Unlock()

	for _, sess := range sessions {
		cCtx, cancel := context.WithTimeout(ctx, voiceCloseTimeout)
		waitWorkerDone(cCtx, sess.getWorkerDone())
		if conn := sess.takeConn(); conn != nil {
			closeVoiceConn(cCtx, conn)
		}
		cancel()
	}
}

func (p *Pipeline) runSessionWorker(ctx context.Context, sess *guildSession) {
	for {
		task, ok := sess.queue.Wait(ctx)
		if !ok {
			return
		}
		// Evaluate remaining queued messages once per message so all chunks share the same speed boost.
		pending := sess.queue.Len()
		task.Request.SpeedBoostMultiplier = BurstSpeedBoostMultiplier(pending)
		if err := p.playOne(ctx, sess, task); err != nil && !errors.Is(err, context.Canceled) {
			p.logger.Error("tts playback failed",
				slog.String("guild_id", sess.guildID.String()),
				slog.Any("err", err),
			)
		}
	}
}

type prefetchedChunk struct {
	opusBlob []byte
	cacheHit bool
	err      error
}

func (p *Pipeline) playOne(ctx context.Context, sess *guildSession, task UtteranceTask) error {
	chunks := task.Chunks
	if len(chunks) == 0 && task.Request.Text != "" {
		chunks = []string{task.Request.Text}
	}
	if len(chunks) == 0 {
		return nil
	}
	startSkipGen := sess.skipGen.Load()

	taskCtx, taskCancel := context.WithCancel(ctx)
	sess.mu.Lock()
	sess.synthCancel = taskCancel
	sess.mu.Unlock()

	var wg sync.WaitGroup
	defer func() {
		sess.mu.Lock()
		sess.synthCancel = nil
		sess.mu.Unlock()
		taskCancel()
		wg.Wait()
	}()

	var ready <-chan prefetchedChunk
	if len(chunks) >= 2 {
		ch := make(chan prefetchedChunk, 1)
		ready = ch
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(ch)
			for _, chunkText := range chunks {
				if taskCtx.Err() != nil || sess.skipGen.Load() != startSkipGen {
					return
				}
				chunkReq := task.Request
				chunkReq.Text = chunkText
				opusBlob, cacheHit, err := p.synth.Synthesize(taskCtx, chunkReq)
				res := prefetchedChunk{
					opusBlob: opusBlob,
					cacheHit: cacheHit,
					err:      err,
				}
				select {
				case ch <- res:
				case <-taskCtx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		}()
	}

	for _, chunkText := range chunks {
		if taskCtx.Err() != nil {
			return taskCtx.Err()
		}
		if sess.skipGen.Load() != startSkipGen {
			return nil
		}

		chunkReq := task.Request
		chunkReq.Text = chunkText

		var res prefetchedChunk
		if ready != nil {
			select {
			case <-taskCtx.Done():
				return taskCtx.Err()
			case got, ok := <-ready:
				if !ok {
					if sess.skipGen.Load() != startSkipGen {
						return nil
					}
					return taskCtx.Err()
				}
				res = got
			}
		} else {
			res.opusBlob, res.cacheHit, res.err = p.synth.Synthesize(taskCtx, chunkReq)
		}

		if sess.skipGen.Load() != startSkipGen {
			return nil
		}
		if res.err != nil {
			return fmt.Errorf("synthesize: %w", res.err)
		}

		stream := p.waitForStream(taskCtx, sess)
		if stream == nil {
			if taskCtx.Err() != nil {
				return taskCtx.Err()
			}
			return errors.New("speech: voice opus stream not attached")
		}

		p.logger.Debug("playing tts utterance",
			slog.String("guild_id", sess.guildID.String()),
			slog.String("provider", chunkReq.Provider),
			slog.Bool("cache_hit", res.cacheHit),
			slog.Int("bytes", len(res.opusBlob)),
		)

		prov := newUtteranceOpusProvider(res.opusBlob)
		stream.SetUtterance(prov)

		pbTimeout := defaultPlaybackTimeout(res.opusBlob)
		if p.playbackTimeoutFn != nil {
			pbTimeout = p.playbackTimeoutFn(res.opusBlob)
		}
		pbTimer := time.NewTimer(pbTimeout)
		select {
		case <-taskCtx.Done():
			pbTimer.Stop()
			prov.Skip()
			return taskCtx.Err()
		case <-prov.Done():
			pbTimer.Stop()
		case <-pbTimer.C:
			prov.Skip()
			prov.Close()
			return fmt.Errorf("speech: playback timed out after %s (voice/DAVE may be stalled)", pbTimeout)
		}

		if sess.skipGen.Load() != startSkipGen {
			return nil
		}

		// Allow disgo defaultAudioSender to transmit 5x 20ms silence frames (0xF8, 0xFF, 0xFE)
		// and SpeakingFlagNone before swapping or finishing.
		grace := p.silenceFn()
		if grace > 0 {
			t := time.NewTimer(grace)
			select {
			case <-taskCtx.Done():
				t.Stop()
				return taskCtx.Err()
			case <-t.C:
			}
		}
	}
	return nil
}

func (p *Pipeline) waitForStream(ctx context.Context, sess *guildSession) *sessionOpusProvider {
	if st := sess.getStream(); st != nil {
		return st
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		moving := sess.moving
		p.mu.Unlock()
		if !moving {
			return sess.getStream()
		}
		t := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
		if st := sess.getStream(); st != nil {
			return st
		}
	}
	return sess.getStream()
}
