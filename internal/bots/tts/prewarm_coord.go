package tts

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/liria24/bots/internal/speech"
)

type prewarmCoordinator struct {
	pipeline *speech.Pipeline
	prewarm  *speech.PrewarmTracker
	voicevox *speech.VoicevoxClient
	chibi    *speech.ChibiProvider
	logger   *slog.Logger
	nowFn    func() time.Time

	prewarmMu     sync.Mutex
	prewarmSeq    uint64
	guildPrewarms map[snowflake.ID]map[uint64]context.CancelFunc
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
		pipeline:      pipeline,
		prewarm:       prewarm,
		voicevox:      voicevox,
		chibi:         chibi,
		logger:        logger,
		nowFn:         nowFn,
		guildPrewarms: make(map[snowflake.ID]map[uint64]context.CancelFunc),
	}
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
	// Under multi-VC operation, mark /join prewarm as unclaimed so joining a VC never evicts
	// MinDwell-protected active slots belonging to other VCs.
	unclaimed := c.pipeline.ActiveSessionCount() > 1
	if err := c.voicevox.Prewarm(pCtx, []int{styleID}, unclaimed); err != nil {
		c.prewarm.Rollback(lease)
		c.logger.Debug("caller /join prewarm failed",
			slog.String("guild_id", guildID.String()),
			slog.Int("style_id", styleID),
			slog.Bool("unclaimed", unclaimed),
			slog.Any("err", err),
		)
	}
}
