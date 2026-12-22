package tts

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/speech"
)

type typingGateKey struct {
	guildID snowflake.ID
	userID  snowflake.ID
}

type prewarmCoordinator struct {
	pipeline *speech.Pipeline
	prewarm  *speech.PrewarmTracker
	voicevox *speech.VoicevoxClient
	chibi    *speech.ChibiProvider
	logger   *slog.Logger
	nowFn    func() time.Time

	prewarmMu         sync.Mutex
	prewarmSeq        uint64
	guildPrewarms     map[snowflake.ID]map[uint64]context.CancelFunc
	typingGateMu      sync.Mutex
	typingPrewarmGate map[typingGateKey]time.Time
}

func newPrewarmCoordinator(
	pipeline *speech.Pipeline,
	prewarm *speech.PrewarmTracker,
	voicevox *speech.VoicevoxClient,
	chibi *speech.ChibiProvider,
	logger *slog.Logger,
	nowFn func() time.Time,
) *prewarmCoordinator {
	return &prewarmCoordinator{
		pipeline:          pipeline,
		prewarm:           prewarm,
		voicevox:          voicevox,
		chibi:             chibi,
		logger:            logger,
		nowFn:             nowFn,
		guildPrewarms:     make(map[snowflake.ID]map[uint64]context.CancelFunc),
		typingPrewarmGate: make(map[typingGateKey]time.Time),
	}
}

func (c *prewarmCoordinator) claimTypingGate(guildID, userID snowflake.ID) bool {
	now := c.nowFn()
	key := typingGateKey{guildID: guildID, userID: userID}
	c.typingGateMu.Lock()
	defer c.typingGateMu.Unlock()
	if c.typingPrewarmGate == nil {
		c.typingPrewarmGate = make(map[typingGateKey]time.Time)
	}
	if last, ok := c.typingPrewarmGate[key]; ok && now.Sub(last) < speech.DefaultPrewarmCooldown {
		return false
	}
	if len(c.typingPrewarmGate) > 1024 {
		cutoff := now.Add(-speech.DefaultPrewarmCooldown)
		for k, ts := range c.typingPrewarmGate {
			if ts.Before(cutoff) {
				delete(c.typingPrewarmGate, k)
			}
		}
	}
	c.typingPrewarmGate[key] = now
	return true
}

func (c *prewarmCoordinator) rollbackTypingGate(guildID, userID snowflake.ID) {
	c.typingGateMu.Lock()
	delete(c.typingPrewarmGate, typingGateKey{guildID: guildID, userID: userID})
	c.typingGateMu.Unlock()
}

func (c *prewarmCoordinator) clearGuildTypingGate(guildID snowflake.ID) {
	c.typingGateMu.Lock()
	for k := range c.typingPrewarmGate {
		if k.guildID == guildID {
			delete(c.typingPrewarmGate, k)
		}
	}
	c.typingGateMu.Unlock()
}

func (c *prewarmCoordinator) clearUserTypingGate(guildID string, userID snowflake.ID) {
	c.typingGateMu.Lock()
	if guildID == "" {
		for k := range c.typingPrewarmGate {
			if k.userID == userID {
				delete(c.typingPrewarmGate, k)
			}
		}
	} else if gid, err := snowflake.Parse(guildID); err == nil {
		delete(c.typingPrewarmGate, typingGateKey{guildID: gid, userID: userID})
	}
	c.typingGateMu.Unlock()
}

func (c *prewarmCoordinator) beginPrewarmContext(guildID snowflake.ID) (context.Context, func(), bool) {
	c.prewarmMu.Lock()
	if c.pipeline.ActiveSessionCount() == 0 {
		c.prewarmMu.Unlock()
		return nil, nil, false
	}
	if _, _, connected := c.pipeline.MonitoredChannels(guildID); !connected {
		c.prewarmMu.Unlock()
		return nil, nil, false
	}
	pCtx, pCancel := context.WithTimeout(context.Background(), prewarmCallTimeout)
	c.prewarmSeq++
	id := c.prewarmSeq
	if c.guildPrewarms[guildID] == nil {
		c.guildPrewarms[guildID] = make(map[uint64]context.CancelFunc)
	}
	c.guildPrewarms[guildID][id] = pCancel
	c.prewarmMu.Unlock()

	cleanup := func() {
		pCancel()
		c.prewarmMu.Lock()
		if m := c.guildPrewarms[guildID]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(c.guildPrewarms, guildID)
			}
		}
		c.prewarmMu.Unlock()
	}
	return pCtx, cleanup, true
}

func (c *prewarmCoordinator) cancelGuildPrewarms(guildID snowflake.ID) {
	c.prewarmMu.Lock()
	m := c.guildPrewarms[guildID]
	delete(c.guildPrewarms, guildID)
	cancels := make([]context.CancelFunc, 0, len(m))
	for _, fn := range m {
		cancels = append(cancels, fn)
	}
	c.prewarmMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (c *prewarmCoordinator) cancelAllPrewarms() {
	c.prewarmMu.Lock()
	var cancels []context.CancelFunc
	for gid, m := range c.guildPrewarms {
		for _, fn := range m {
			cancels = append(cancels, fn)
		}
		delete(c.guildPrewarms, gid)
	}
	c.prewarmMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (c *prewarmCoordinator) runTypingPrewarmResult(guildID snowflake.ID, styleID int, lease speech.PrewarmLease) bool {
	pCtx, cleanup, ok := c.beginPrewarmContext(guildID)
	if !ok {
		c.prewarm.Rollback(lease)
		return false
	}
	defer cleanup()
	if err := c.voicevox.Prewarm(pCtx, []int{styleID}, true); err != nil {
		c.prewarm.Rollback(lease)
		c.logger.Debug("predictive TYPING_START prewarm failed",
			slog.String("guild_id", guildID.String()),
			slog.Int("style_id", styleID),
			slog.Any("err", err),
		)
		return false
	}
	return true
}

func (c *prewarmCoordinator) runChibiPrewarm(guildID snowflake.ID) bool {
	if c.chibi == nil {
		return false
	}
	pCtx, cleanup, ok := c.beginPrewarmContext(guildID)
	if !ok {
		return false
	}
	defer cleanup()
	if err := c.chibi.Prewarm(pCtx); err != nil {
		c.logger.Debug("chibi prewarm failed",
			slog.String("guild_id", guildID.String()),
			slog.Any("err", err),
		)
		return false
	}
	return true
}

func (c *prewarmCoordinator) runJoinPrewarm(guildID snowflake.ID, styleID int) {
	lease, ok := c.prewarm.TryAcquirePrewarm(styleID)
	if !ok {
		return
	}
	pCtx, cleanup, ok := c.beginPrewarmContext(guildID)
	if !ok {
		c.prewarm.Rollback(lease)
		return
	}
	defer cleanup()
	if err := c.voicevox.Prewarm(pCtx, []int{styleID}, false); err != nil {
		c.prewarm.Rollback(lease)
		c.logger.Debug("caller /join prewarm failed",
			slog.String("guild_id", guildID.String()),
			slog.Int("style_id", styleID),
			slog.Any("err", err),
		)
	}
}
