package speech

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
)

const (
	// silenceFlushGrace waits for disgo's defaultAudioSender to emit 5x 20ms Opus silence frames
	// (0xF8, 0xFF, 0xFE) and SpeakingFlagNone before attaching the next utterance provider.
	silenceFlushGrace = 160 * time.Millisecond
)

// utteranceOpusProvider wraps disgo's voice.NewOpusReader per utterance.
// IMPORTANT: voice.OpusReader wraps io.EOF with fmt.Errorf, while disgo's defaultAudioSender
// checks `err != io.EOF`. Unwrapping errors.Is(err, io.EOF) to plain io.EOF ensures
// defaultAudioSender emits the 5 Opus silence frames and SpeakingFlagNone cleanly without log spam.
type utteranceOpusProvider struct {
	reader   *voice.OpusReader
	done     chan struct{}
	doneOnce sync.Once
	skipped  atomic.Bool
}

func newUtteranceOpusProvider(opusBlob []byte) *utteranceOpusProvider {
	return &utteranceOpusProvider{
		reader: voice.NewOpusReader(bytes.NewReader(opusBlob)),
		done:   make(chan struct{}),
	}
}

func (p *utteranceOpusProvider) ProvideOpusFrame() ([]byte, error) {
	if p.skipped.Load() {
		p.markDone()
		return nil, io.EOF
	}
	frame, err := p.reader.ProvideOpusFrame()
	if err != nil {
		if errors.Is(err, io.EOF) {
			p.markDone()
			return nil, io.EOF
		}
		p.markDone()
		return nil, err
	}
	return frame, nil
}

func (p *utteranceOpusProvider) Close() {
	p.reader.Close()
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

// VoiceManager abstracts disgo voice.Manager for pipeline tests and runtime.
type VoiceManager interface {
	CreateConn(guildID snowflake.ID) voice.Conn
	GetConn(guildID snowflake.ID) voice.Conn
	Close(ctx context.Context)
}

type guildSession struct {
	guildID        snowflake.ID
	voiceChannelID snowflake.ID
	textChannelID  snowflake.ID
	conn           voice.Conn
	queue          *GuildQueue
	cancel         context.CancelFunc

	mu       sync.Mutex
	provider *utteranceOpusProvider
	// Tracks active non-bot members per channel inside the guild for empty-VC auto-disconnect.
	vcMembers map[snowflake.ID]map[snowflake.ID]struct{}
}

// Pipeline orchestrates per-guild voice connections, async VC opening, bounded FIFO playback,
// empty-VC auto-disconnect, and forced VC move tracking.
type Pipeline struct {
	synth     Synthesizer
	logger    *slog.Logger
	silenceFn func() time.Duration

	mgrMu     sync.RWMutex
	voiceMgr  VoiceManager
	botUserID snowflake.ID

	mu       sync.Mutex
	sessions map[snowflake.ID]*guildSession
}

// NewPipeline creates a voice speech Pipeline.
func NewPipeline(synth Synthesizer, logger *slog.Logger) *Pipeline {
	if logger == nil {
		logger = slog.Default()
	}
	return &Pipeline{
		synth:     synth,
		logger:    logger.With(slog.String("component", "speech-pipeline")),
		silenceFn: func() time.Duration { return silenceFlushGrace },
		sessions:  make(map[snowflake.ID]*guildSession),
	}
}

// SetVoiceManager binds the disgo voice.Manager and self bot user ID.
func (p *Pipeline) SetVoiceManager(mgr VoiceManager, botUserID snowflake.ID) {
	p.mgrMu.Lock()
	p.voiceMgr = mgr
	p.botUserID = botUserID
	p.mgrMu.Unlock()
}

func (p *Pipeline) getVoiceManager() (VoiceManager, snowflake.ID) {
	p.mgrMu.RLock()
	mgr, uid := p.voiceMgr, p.botUserID
	p.mgrMu.RUnlock()
	return mgr, uid
}

// Join initiates an asynchronous voice connection to voiceChannelID (never blocking Gateway handlers)
// and monitors textChannelID for messages to speak.
func (p *Pipeline) Join(
	ctx context.Context,
	guildID snowflake.ID,
	voiceChannelID snowflake.ID,
	textChannelID snowflake.ID,
	initialMembers map[snowflake.ID]struct{},
	onReady func(err error),
) error {
	mgr, _ := p.getVoiceManager()
	if mgr == nil {
		return errors.New("speech: voice manager not ready")
	}

	p.mu.Lock()
	if existing, ok := p.sessions[guildID]; ok {
		p.stopSessionLocked(guildID, existing)
	}

	conn := mgr.CreateConn(guildID)
	sCtx, cancel := context.WithCancel(context.Background())
	sess := &guildSession{
		guildID:        guildID,
		voiceChannelID: voiceChannelID,
		textChannelID:  textChannelID,
		conn:           conn,
		queue:          NewGuildQueue(MaxGuildQueueSize),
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
	p.mu.Unlock()

	// CRITICAL: conn.Open MUST run asynchronously outside Gateway event listener threads to avoid deadlocks.
	go func() {
		openCtx, openCancel := context.WithTimeout(ctx, 15*time.Second)
		defer openCancel()

		err := conn.Open(openCtx, voiceChannelID, false, true)
		if err != nil {
			p.logger.Error("failed to open voice connection",
				slog.String("guild_id", guildID.String()),
				slog.String("channel_id", voiceChannelID.String()),
				slog.Any("err", err),
			)
			p.Leave(context.Background(), guildID)
			if onReady != nil {
				onReady(err)
			}
			return
		}
		go p.runSessionWorker(sCtx, sess)
		if onReady != nil {
			onReady(nil)
		}
	}()

	return nil
}

// Leave disconnects the bot from guildID's VC and clears queued utterances.
func (p *Pipeline) Leave(ctx context.Context, guildID snowflake.ID) bool {
	p.mu.Lock()
	sess, ok := p.sessions[guildID]
	if ok {
		p.stopSessionLocked(guildID, sess)
	}
	p.mu.Unlock()
	if !ok {
		return false
	}

	closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sess.conn.Close(closeCtx)
	return true
}

func (p *Pipeline) stopSessionLocked(guildID snowflake.ID, sess *guildSession) {
	delete(p.sessions, guildID)
	sess.cancel()
	sess.queue.Clear()
	sess.mu.Lock()
	if sess.provider != nil {
		sess.provider.Skip()
	}
	sess.mu.Unlock()
}

// EnqueueText chunks raw message content (<=100 runes) and queues utterances for the guild
// ONLY if the bot is connected and monitoring textChannelID.
func (p *Pipeline) EnqueueText(guildID, textChannelID snowflake.ID, rawText string, styleID int, speedScale float64, volumePercent int, maxChunkRunes int) (int, error) {
	p.mu.Lock()
	sess, ok := p.sessions[guildID]
	var monitoredCh snowflake.ID
	if ok {
		monitoredCh = sess.textChannelID
	}
	p.mu.Unlock()

	if !ok || monitoredCh != textChannelID {
		return 0, nil
	}

	chunks := ChunkText(rawText, maxChunkRunes)
	if len(chunks) == 0 {
		return 0, nil
	}
	volPct := NormalizeVolumePercent(volumePercent)
	enqueued := 0
	for _, c := range chunks {
		if err := sess.queue.Push(UtteranceTask{
			Text:          c,
			StyleID:       styleID,
			SpeedScale:    speedScale,
			VolumePercent: volPct,
		}); err != nil {
			return enqueued, err
		}
		enqueued++
	}
	return enqueued, nil
}

// Skip aborts the currently playing utterance and clears pending queue entries for guildID.
func (p *Pipeline) Skip(guildID snowflake.ID) bool {
	p.mu.Lock()
	sess, ok := p.sessions[guildID]
	p.mu.Unlock()
	if !ok {
		return false
	}
	sess.queue.Clear()
	sess.mu.Lock()
	if sess.provider != nil {
		sess.provider.Skip()
	}
	sess.mu.Unlock()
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
// and handles admin drag-moves (closing old conn, asynchronously re-opening on destination VC,
// and retargeting Text-in-Voice monitoring if applicable).
func (p *Pipeline) HandleVoiceStateUpdate(vs discord.VoiceState, isBot bool) {
	_, botID := p.getVoiceManager()
	if botID == 0 {
		return
	}

	p.mu.Lock()
	sess, ok := p.sessions[vs.GuildID]
	if !ok {
		p.mu.Unlock()
		return
	}

	// Case 1: Update for the TTS bot itself.
	if vs.UserID == botID {
		if vs.ChannelID == nil || *vs.ChannelID == 0 {
			// Disconnected externally -> tear down cleanly.
			p.stopSessionLocked(vs.GuildID, sess)
			p.mu.Unlock()
			go func() {
				cCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				sess.conn.Close(cCtx)
			}()
			return
		}
		if *vs.ChannelID != sess.voiceChannelID {
			// Bot was force-moved by an admin to a new VC.
			oldVC := sess.voiceChannelID
			newVC := *vs.ChannelID
			sess.voiceChannelID = newVC
			if sess.textChannelID == oldVC {
				// Track Text-in-Voice on the new VC automatically.
				sess.textChannelID = newVC
			}
			oldConn := sess.conn
			mgr, _ := p.getVoiceManager()
			p.mu.Unlock()

			go func() {
				cCtx, cCancel := context.WithTimeout(context.Background(), 5*time.Second)
				oldConn.Close(cCtx)
				cCancel()

				if mgr == nil {
					return
				}
				newConn := mgr.CreateConn(vs.GuildID)
				p.mu.Lock()
				if cur, ok := p.sessions[vs.GuildID]; ok && cur == sess {
					cur.conn = newConn
				} else {
					p.mu.Unlock()
					nCtx, nCancel := context.WithTimeout(context.Background(), 3*time.Second)
					newConn.Close(nCtx)
					nCancel()
					return
				}
				p.mu.Unlock()

				oCtx, oCancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer oCancel()
				if err := newConn.Open(oCtx, newVC, false, true); err != nil {
					p.logger.Error("failed to reconnect after forced VC move",
						slog.String("guild_id", vs.GuildID.String()),
						slog.String("new_vc", newVC.String()),
						slog.Any("err", err),
					)
					p.Leave(context.Background(), vs.GuildID)
				} else {
					p.logger.Info("followed forced VC move",
						slog.String("guild_id", vs.GuildID.String()),
						slog.String("old_vc", oldVC.String()),
						slog.String("new_vc", newVC.String()),
					)
				}
			}()
			return
		}
		p.mu.Unlock()
		return
	}

	// Case 2: Human/other member voice state update -> update tracked non-bot members.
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
	remaining := len(sess.vcMembers[sess.voiceChannelID])
	if remaining == 0 {
		p.stopSessionLocked(vs.GuildID, sess)
		p.mu.Unlock()
		p.logger.Info("auto-leaving empty voice channel",
			slog.String("guild_id", vs.GuildID.String()),
			slog.String("channel_id", sess.voiceChannelID.String()),
		)
		go func() {
			cCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			sess.conn.Close(cCtx)
		}()
		return
	}
	p.mu.Unlock()
}

// Shutdown disconnects all active voice sessions gracefully.
func (p *Pipeline) Shutdown(ctx context.Context) {
	p.mu.Lock()
	sessions := make([]*guildSession, 0, len(p.sessions))
	for gid, sess := range p.sessions {
		p.stopSessionLocked(gid, sess)
		sessions = append(sessions, sess)
	}
	p.mu.Unlock()

	for _, sess := range sessions {
		sess.conn.Close(ctx)
	}
}

func (p *Pipeline) runSessionWorker(ctx context.Context, sess *guildSession) {
	for {
		task, ok := sess.queue.Wait(ctx)
		if !ok {
			return
		}
		if err := p.playOne(ctx, sess, task); err != nil && !errors.Is(err, context.Canceled) {
			p.logger.Error("tts playback failed",
				slog.String("guild_id", sess.guildID.String()),
				slog.Any("err", err),
			)
		}
	}
}

func (p *Pipeline) playOne(ctx context.Context, sess *guildSession, task UtteranceTask) error {
	opusBlob, cacheHit, err := p.synth.Synthesize(ctx, task.Text, task.StyleID, task.SpeedScale, task.VolumePercent)
	if err != nil {
		return fmt.Errorf("synthesize: %w", err)
	}
	p.logger.Debug("playing tts utterance",
		slog.String("guild_id", sess.guildID.String()),
		slog.Bool("cache_hit", cacheHit),
		slog.Int("bytes", len(opusBlob)),
	)

	prov := newUtteranceOpusProvider(opusBlob)
	sess.mu.Lock()
	sess.provider = prov
	sess.mu.Unlock()

	sess.conn.SetOpusFrameProvider(prov)

	select {
	case <-ctx.Done():
		prov.Skip()
		return ctx.Err()
	case <-prov.Done():
	}

	// Allow disgo defaultAudioSender to transmit 5x 20ms silence frames (0xF8, 0xFF, 0xFE)
	// and SpeakingFlagNone before swapping or finishing.
	grace := p.silenceFn()
	if grace > 0 {
		t := time.NewTimer(grace)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}

	sess.mu.Lock()
	if sess.provider == prov {
		sess.provider = nil
	}
	sess.mu.Unlock()
	return nil
}
