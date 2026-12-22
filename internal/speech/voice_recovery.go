package speech

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
	"github.com/gorilla/websocket"
)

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
