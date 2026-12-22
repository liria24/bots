package speech

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
	"github.com/gorilla/websocket"
)

const (
	defaultVoiceGatewayWriteTimeout   = 5 * time.Second
	defaultVoiceGatewayCloseTimeout   = time.Second
	defaultVoiceGatewayReconnectDelay = time.Second
	defaultVoiceGatewayMaxDelay       = 10 * time.Second
	defaultVoiceGatewayMaxAttempts    = 5
)

type voiceResumeWireData struct {
	GuildID   snowflake.ID `json:"server_id"`
	SessionID string       `json:"session_id"`
	Token     string       `json:"token"`
	SeqAck    int          `json:"seq_ack"`
}

// reliableVoiceGateway implements disgo's voice.Gateway interface with fixes for:
//   - False zombie disconnects caused by recording lastHeartbeatSent after WriteMessage
//   - Inverted heartbeat send error handling and public Send() check during handshake
//   - Discord Voice Gateway v8 JSON "seq", Resume "seq_ack", and initial seq=-1 semantics
//   - Resume state reset when token/endpoint/channel/session changes or on non-reconnectable closes
//   - Safe connection-scoped closing, single-flight reconnects, write deadlines, and no statusMu lock across I/O
type reliableVoiceGateway struct {
	logger           *slog.Logger
	daveSession      godave.Session
	eventHandlerFunc voice.EventHandlerFunc
	closeHandlerFunc voice.CloseHandlerFunc

	scheme               string
	dialer               *websocket.Dialer
	baseReconnectDelay   time.Duration
	maxReconnectDelay    time.Duration
	maxReconnectAttempts int

	stateMu sync.Mutex
	state   voice.State

	seqMu               sync.Mutex
	ssrc                uint32
	seq                 int
	daveProtocolVersion atomic.Int32

	connMu   sync.Mutex
	conn     *websocket.Conn
	statusMu sync.Mutex
	status   voice.Status

	heartbeatMu           sync.Mutex
	heartbeatCancel       context.CancelFunc
	lastHeartbeatSent     time.Time
	lastHeartbeatReceived time.Time
	lastRTT               time.Duration
	lastNonce             int64
	awaitingAck           bool

	reconnecting atomic.Bool

	lifetimeMu     sync.Mutex
	lifetimeCtx    context.Context
	lifetimeCancel context.CancelFunc
}

func newReliableVoiceGateway(
	logger *slog.Logger,
	daveSession godave.Session,
	eventHandlerFunc voice.EventHandlerFunc,
	closeHandlerFunc voice.CloseHandlerFunc,
) *reliableVoiceGateway {
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	gw := &reliableVoiceGateway{
		logger:               logger.With(slog.String("component", "reliable-voice-gateway")),
		daveSession:          daveSession,
		eventHandlerFunc:     eventHandlerFunc,
		closeHandlerFunc:     closeHandlerFunc,
		scheme:               "wss",
		dialer:               websocket.DefaultDialer,
		baseReconnectDelay:   defaultVoiceGatewayReconnectDelay,
		maxReconnectDelay:    defaultVoiceGatewayMaxDelay,
		maxReconnectAttempts: defaultVoiceGatewayMaxAttempts,
		seq:                  -1,
		lifetimeCtx:          ctx,
		lifetimeCancel:       cancel,
	}
	gw.daveProtocolVersion.Store(-1)
	return gw
}

func (g *reliableVoiceGateway) DaveProtocolVersion() int {
	return int(g.daveProtocolVersion.Load())
}

func (g *reliableVoiceGateway) SSRC() uint32 {
	g.seqMu.Lock()
	defer g.seqMu.Unlock()
	return g.ssrc
}

func (g *reliableVoiceGateway) setSSRC(ssrc uint32) {
	g.seqMu.Lock()
	g.ssrc = ssrc
	g.seqMu.Unlock()
}

func (g *reliableVoiceGateway) getSeq() int {
	g.seqMu.Lock()
	defer g.seqMu.Unlock()
	return g.seq
}

func (g *reliableVoiceGateway) setSeq(seq int) {
	g.seqMu.Lock()
	g.seq = seq
	g.seqMu.Unlock()
}

func (g *reliableVoiceGateway) ssrcAndSeq() (uint32, int) {
	g.seqMu.Lock()
	defer g.seqMu.Unlock()
	return g.ssrc, g.seq
}

func (g *reliableVoiceGateway) resetSeqSSRC() {
	g.seqMu.Lock()
	g.ssrc = 0
	g.seq = -1
	g.seqMu.Unlock()
	g.daveProtocolVersion.Store(-1)
}

func (g *reliableVoiceGateway) getState() voice.State {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	return g.state
}

func (g *reliableVoiceGateway) setStateAndMaybeResetResume(state voice.State) {
	g.stateMu.Lock()
	prev := g.state
	g.state = state
	g.stateMu.Unlock()
	if state.SessionID != prev.SessionID ||
		state.Token != prev.Token ||
		state.Endpoint != prev.Endpoint ||
		state.ChannelID != prev.ChannelID {
		g.resetSeqSSRC()
	}
}

func (g *reliableVoiceGateway) Status() voice.Status {
	g.statusMu.Lock()
	defer g.statusMu.Unlock()
	return g.status
}

func (g *reliableVoiceGateway) setStatus(status voice.Status) {
	g.statusMu.Lock()
	g.status = status
	g.statusMu.Unlock()
}

func (g *reliableVoiceGateway) Latency() time.Duration {
	g.heartbeatMu.Lock()
	defer g.heartbeatMu.Unlock()
	if g.lastRTT < 0 {
		return 0
	}
	return g.lastRTT
}

func (g *reliableVoiceGateway) lifetime() context.Context {
	g.lifetimeMu.Lock()
	defer g.lifetimeMu.Unlock()
	return g.lifetimeCtx
}

func mergeContexts(a, b context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(a)
	stop := context.AfterFunc(b, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (g *reliableVoiceGateway) Open(ctx context.Context, state voice.State) error {
	g.lifetimeMu.Lock()
	if g.lifetimeCtx.Err() != nil {
		g.lifetimeCtx, g.lifetimeCancel = context.WithCancel(context.Background())
	}
	lifetimeCtx := g.lifetimeCtx
	g.lifetimeMu.Unlock()

	mergedCtx, cancel := mergeContexts(ctx, lifetimeCtx)
	defer cancel()

	return g.doReconnect(mergedCtx, state, 0)
}

func (g *reliableVoiceGateway) open(ctx context.Context, state voice.State) error {
	g.connMu.Lock()
	if g.conn != nil {
		g.connMu.Unlock()
		return discord.ErrGatewayAlreadyConnected
	}

	g.setStateAndMaybeResetResume(state)
	g.setStatus(voice.StatusConnecting)

	scheme := g.scheme
	if scheme == "" {
		scheme = "wss"
	}
	dialer := g.dialer
	if dialer == nil {
		dialer = websocket.DefaultDialer
	}
	gatewayURL := fmt.Sprintf("%s://%s?v=%d", scheme, state.Endpoint, voice.GatewayVersion)
	conn, rs, err := dialer.DialContext(ctx, gatewayURL, nil)
	if err != nil {
		var body []byte
		if rs != nil {
			data, _ := io.ReadAll(io.LimitReader(rs.Body, 4096))
			_ = rs.Body.Close()
			body = data
		}
		g.setStatus(voice.StatusDisconnected)
		g.connMu.Unlock()
		g.logger.ErrorContext(ctx, "error connecting to the voice gateway",
			slog.Any("err", err),
			slog.String("url", gatewayURL),
			slog.String("body", string(body)),
		)
		return err
	}

	conn.SetCloseHandler(func(int, string) error {
		return nil
	})
	if g.daveSession != nil {
		g.daveSession.SetChannelID(godave.ChannelID(state.ChannelID))
	}
	g.conn = conn
	g.connMu.Unlock()

	g.setStatus(voice.StatusWaitingForHello)

	var readyOnce sync.Once
	readyChan := make(chan error, 1)
	go g.listen(conn, func(err error) {
		readyOnce.Do(func() {
			readyChan <- err
			close(readyChan)
		})
	})

	select {
	case <-ctx.Done():
		g.closeConnIfMatch(conn, websocket.CloseServiceRestart, "open canceled")
		return ctx.Err()
	case err = <-readyChan:
		if err != nil {
			// Use CloseServiceRestart instead of CloseNormalClosure so transient handshake EOFs preserve resume state.
			g.closeConnIfMatch(conn, websocket.CloseServiceRestart, "handshake failed")
			return fmt.Errorf("failed to open voice gateway connection: %w", err)
		}
	}
	return nil
}

func (g *reliableVoiceGateway) Close() {
	g.CloseWithCode(websocket.CloseNormalClosure, "Shutting down")
}

func (g *reliableVoiceGateway) CloseWithCode(code int, message string) {
	g.lifetimeMu.Lock()
	g.lifetimeCancel()
	g.lifetimeMu.Unlock()

	g.closeConnIfMatch(nil, code, message)
}

func (g *reliableVoiceGateway) closeConnIfMatch(expected *websocket.Conn, code int, message string) bool {
	g.connMu.Lock()
	if expected != nil && g.conn != expected {
		g.connMu.Unlock()
		return false
	}
	conn := g.conn
	g.conn = nil
	if conn != nil {
		g.cancelHeartbeat()
		g.setStatus(voice.StatusDisconnected)
	} else if expected == nil {
		g.cancelHeartbeat()
		g.setStatus(voice.StatusDisconnected)
	}
	g.connMu.Unlock()

	if conn != nil {
		_ = conn.SetWriteDeadline(time.Now().Add(defaultVoiceGatewayCloseTimeout))
		if err := conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(code, message)); err != nil && !errors.Is(err, websocket.ErrCloseSent) {
			g.logger.Debug("error writing voice gateway close frame", slog.Any("err", err))
		}
		_ = conn.Close()
	}

	if code == websocket.CloseNormalClosure || code == websocket.CloseGoingAway {
		g.resetSeqSSRC()
	}
	return conn != nil
}

func (g *reliableVoiceGateway) Send(ctx context.Context, opCode voice.Opcode, data voice.GatewayMessageData) error {
	if g.Status() != voice.StatusReady {
		return discord.ErrShardNotReady
	}
	g.connMu.Lock()
	defer g.connMu.Unlock()
	if g.Status() != voice.StatusReady {
		return discord.ErrShardNotReady
	}
	return g.sendInternalLocked(ctx, opCode, data)
}

func (g *reliableVoiceGateway) sendInternal(ctx context.Context, opCode voice.Opcode, data any) error {
	g.connMu.Lock()
	defer g.connMu.Unlock()
	return g.sendInternalLocked(ctx, opCode, data)
}

func (g *reliableVoiceGateway) sendInternalLocked(ctx context.Context, opCode voice.Opcode, data any) error {
	// Explicit outgoing binary opcode list avoids disgo v0.20.1's wrong Opcode.IsBinary() (21 vs 25).
	if opCode == voice.OpcodeDaveMLSKeyPackage || opCode == voice.OpcodeDaveMLSCommitWelcome {
		var payload []byte
		switch v := data.(type) {
		case voice.GatewayMessageDataDaveMLSKeyPackage:
			payload = []byte(v)
		case voice.GatewayMessageDataDaveMLSCommitWelcome:
			payload = []byte(v)
		case []byte:
			payload = v
		default:
			return fmt.Errorf("unsupported binary voice opcode %d payload %T", opCode, data)
		}
		buf := make([]byte, 1+len(payload))
		buf[0] = uint8(opCode)
		copy(buf[1:], payload)
		return g.sendLocked(ctx, websocket.BinaryMessage, buf)
	}

	msg := struct {
		Op voice.Opcode `json:"op"`
		D  any          `json:"d,omitempty"`
	}{
		Op: opCode,
		D:  data,
	}
	encoded, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return g.sendLocked(ctx, websocket.TextMessage, encoded)
}

func (g *reliableVoiceGateway) sendLocked(ctx context.Context, messageType int, data []byte) error {
	if g.conn == nil {
		return voice.ErrGatewayNotConnected
	}
	dl := time.Now().Add(defaultVoiceGatewayWriteTimeout)
	if ctx != nil {
		if ctxDL, ok := ctx.Deadline(); ok {
			dl = ctxDL
		}
	}
	_ = g.conn.SetWriteDeadline(dl)
	return g.conn.WriteMessage(messageType, data)
}

func (g *reliableVoiceGateway) startHeartbeat(conn *websocket.Conn, interval time.Duration) {
	if interval <= 0 {
		g.logger.Warn("ignoring non-positive voice heartbeat interval", slog.Duration("interval", interval))
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	g.heartbeatMu.Lock()
	prevCancel := g.heartbeatCancel
	g.heartbeatCancel = cancel
	g.lastHeartbeatReceived = time.Now()
	g.awaitingAck = false
	g.heartbeatMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	go g.heartbeat(ctx, conn, interval)
}

func (g *reliableVoiceGateway) cancelHeartbeat() {
	g.heartbeatMu.Lock()
	cancel := g.heartbeatCancel
	g.heartbeatCancel = nil
	g.awaitingAck = false
	g.heartbeatMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (g *reliableVoiceGateway) heartbeat(ctx context.Context, conn *websocket.Conn, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			g.heartbeatMu.Lock()
			zombie := g.awaitingAck
			lastReceived := g.lastHeartbeatReceived
			g.heartbeatMu.Unlock()
			if zombie {
				g.logger.Warn("ACK of last voice heartbeat not received, connection went zombie",
					slog.Duration("last_heartbeat_ago", time.Since(lastReceived)),
				)
				g.closeAndReconnect(conn, "heartbeat ACK not received")
				return
			}
			g.sendHeartbeat(conn, interval)
		}
	}
}

func (g *reliableVoiceGateway) sendHeartbeat(conn *websocket.Conn, timeout time.Duration) {
	now := time.Now()
	g.heartbeatMu.Lock()
	nonce := now.UnixMilli()
	if nonce <= g.lastNonce {
		nonce = g.lastNonce + 1
	}
	// Record nonce, timestamp, and awaitingAck BEFORE WriteMessage so ultra-fast ACKs cannot race ahead.
	g.lastNonce = nonce
	g.lastHeartbeatSent = now
	g.awaitingAck = true
	g.heartbeatMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := g.sendInternal(ctx, voice.OpcodeHeartbeat, voice.GatewayMessageDataHeartbeat{
		T:      nonce,
		SeqAck: g.getSeq(),
	})
	if err != nil {
		g.heartbeatMu.Lock()
		if g.lastNonce == nonce {
			g.awaitingAck = false
		}
		g.heartbeatMu.Unlock()
		if errors.Is(err, voice.ErrGatewayNotConnected) || errors.Is(err, syscall.EPIPE) || errors.Is(err, net.ErrClosed) {
			return
		}
		g.logger.Error("failed to send voice heartbeat", slog.Any("err", err))
		g.closeAndReconnect(conn, "heartbeat send error")
	}
}

func (g *reliableVoiceGateway) closeAndReconnect(conn *websocket.Conn, reason string) {
	if g.closeConnIfMatch(conn, websocket.CloseServiceRestart, reason) {
		g.spawnReconnect()
	}
}

func (g *reliableVoiceGateway) spawnReconnect() {
	if !g.reconnecting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer g.reconnecting.Store(false)
		state := g.getState()
		maxAttempts := g.maxReconnectAttempts
		if maxAttempts <= 0 {
			maxAttempts = defaultVoiceGatewayMaxAttempts
		}
		err := g.doReconnect(g.lifetime(), state, maxAttempts)
		if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, discord.ErrGatewayAlreadyConnected) {
			return
		}
		g.logger.Error("failed to reopen voice gateway", slog.Any("err", err))
		if g.closeHandlerFunc != nil {
			g.closeHandlerFunc(g, err)
		}
	}()
}

func (g *reliableVoiceGateway) doReconnect(ctx context.Context, state voice.State, maxAttempts int) error {
	var err error
	attempt := 0
	delay := time.Duration(0)
	for {
		if maxAttempts > 0 && attempt >= maxAttempts {
			return fmt.Errorf("failed to reconnect voice gateway after %d attempts: %w", maxAttempts, err)
		}
		attempt++

		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		err = g.open(ctx, state)
		if err == nil {
			return nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, discord.ErrGatewayAlreadyConnected) || errors.Is(err, discord.ErrGatewayPayload) {
			return err
		}

		var closeErr *websocket.CloseError
		if errors.As(err, &closeErr) {
			closeCode := voice.GatewayCloseEventCodeByCode(closeErr.Code)
			if !closeCode.Reconnect {
				g.resetSeqSSRC()
				return err
			}
		}

		g.logger.Error("failed to reconnect voice gateway",
			slog.Any("err", err),
			slog.Int("attempt", attempt),
			slog.Duration("delay", delay),
		)
		g.setStatus(voice.StatusDisconnected)
		delay = g.nextReconnectDelay(delay)
	}
}

func (g *reliableVoiceGateway) nextReconnectDelay(delay time.Duration) time.Duration {
	base := g.baseReconnectDelay
	if base <= 0 {
		base = defaultVoiceGatewayReconnectDelay
	}
	maxD := g.maxReconnectDelay
	if maxD <= 0 {
		maxD = defaultVoiceGatewayMaxDelay
	}
	if delay <= 0 {
		return min(base, maxD)
	}
	return min(delay*2, maxD)
}

func (g *reliableVoiceGateway) identify() error {
	state := g.getState()
	maxDave := 0
	if g.daveSession != nil {
		maxDave = g.daveSession.MaxSupportedProtocolVersion()
	}
	g.setStatus(voice.StatusIdentifying)

	identify := voice.GatewayMessageDataIdentify{
		GuildID:                state.GuildID,
		UserID:                 state.UserID,
		SessionID:              state.SessionID,
		Token:                  state.Token,
		MaxDaveProtocolVersion: maxDave,
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultVoiceGatewayWriteTimeout)
	defer cancel()
	if err := g.sendInternal(ctx, voice.OpcodeIdentify, identify); err != nil {
		return err
	}
	g.setStatus(voice.StatusWaitingForReady)
	return nil
}

func (g *reliableVoiceGateway) resume(seqAck int) error {
	state := g.getState()
	g.setStatus(voice.StatusResuming)

	resume := voiceResumeWireData{
		GuildID:   state.GuildID,
		SessionID: state.SessionID,
		Token:     state.Token,
		SeqAck:    seqAck,
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultVoiceGatewayWriteTimeout)
	defer cancel()
	return g.sendInternal(ctx, voice.OpcodeResume, resume)
}

func (g *reliableVoiceGateway) listen(conn *websocket.Conn, ready func(error)) {
	defer ready(nil)

	for {
		mt, reader, err := conn.NextReader()
		if err != nil {
			if g.Status() != voice.StatusReady {
				ready(err)
				return
			}
			g.connMu.Lock()
			sameConn := g.conn == conn
			g.connMu.Unlock()
			if !sameConn {
				return
			}

			reconnect := true
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				closeCode := voice.GatewayCloseEventCodeByCode(closeErr.Code)
				reconnect = closeCode.Reconnect
				args := []any{
					slog.Bool("reconnect", reconnect),
					slog.Int("code", closeErr.Code),
					slog.String("error", closeErr.Text),
				}
				if reconnect {
					g.logger.Warn("voice gateway close received", args...)
				} else {
					g.logger.Error("voice gateway close received", args...)
				}
			} else if errors.Is(err, net.ErrClosed) {
				reconnect = false
			} else {
				g.logger.Warn("failed to read next message from voice gateway", slog.Any("err", err))
			}

			if !reconnect {
				g.resetSeqSSRC()
			}
			if !g.closeConnIfMatch(conn, websocket.CloseServiceRestart, "reconnecting") {
				return
			}
			if reconnect {
				g.spawnReconnect()
				return
			}
			if g.closeHandlerFunc != nil {
				go g.closeHandlerFunc(g, err)
			}
			return
		}

		msg, hasSeq, err := g.parseMessage(mt, reader)
		if err != nil {
			g.logger.Error("error while parsing voice gateway event", slog.Any("err", err))
			st := g.Status()
			if st == voice.StatusWaitingForHello || st == voice.StatusWaitingForReady || st == voice.StatusResuming {
				ready(discord.ErrGatewayPayload)
				return
			}
			continue
		}

		if hasSeq {
			g.setSeq(msg.Seq)
		}

		switch msg.Op {
		case voice.OpcodeHello:
			d, ok := msg.D.(voice.GatewayMessageDataHello)
			if !ok {
				ready(discord.ErrGatewayPayload)
				return
			}
			g.startHeartbeat(conn, time.Duration(d.HeartbeatInterval)*time.Millisecond)
			if ssrc, seq := g.ssrcAndSeq(); ssrc != 0 && seq >= 0 {
				err = g.resume(seq)
			} else {
				err = g.identify()
			}
			if err != nil {
				ready(err)
				return
			}

		case voice.OpcodeReady:
			d, ok := msg.D.(voice.GatewayMessageDataReady)
			if !ok {
				ready(discord.ErrGatewayPayload)
				return
			}
			g.setStatus(voice.StatusReady)
			g.setSSRC(d.SSRC)
			ready(nil)

		case voice.OpcodeResumed:
			g.setStatus(voice.StatusReady)
			ready(nil)

		case voice.OpcodeHeartbeatACK:
			d, ok := msg.D.(voice.GatewayMessageDataHeartbeatACK)
			if !ok {
				continue
			}
			ackAt := time.Now()
			g.heartbeatMu.Lock()
			if g.awaitingAck && d.T == g.lastNonce {
				g.lastHeartbeatReceived = ackAt
				g.lastRTT = ackAt.Sub(g.lastHeartbeatSent)
				g.awaitingAck = false
			}
			g.heartbeatMu.Unlock()

		case voice.OpcodeSessionDescription:
			if d, ok := msg.D.(voice.GatewayMessageDataSessionDescription); ok {
				g.daveProtocolVersion.Store(int32(d.DaveProtocolVersion))
				// Let conn.handleMessage run SetSecretKey BEFORE DAVE().Ready() flips true (DAVE v0 safety).
				if g.eventHandlerFunc != nil {
					g.eventHandlerFunc(g, msg.Op, msg.Seq, msg.D)
				}
				if g.daveSession != nil {
					g.daveSession.OnSelectProtocolAck(uint16(d.DaveProtocolVersion))
				}
				continue
			}

		case voice.OpcodeClientsConnect:
			if d, ok := msg.D.(voice.GatewayMessageDataClientsConnect); ok && g.daveSession != nil {
				for _, userID := range d.UserIDs {
					g.daveSession.AddUser(godave.UserID(userID.String()))
				}
			}

		case voice.OpcodeClientDisconnect:
			if d, ok := msg.D.(voice.GatewayMessageDataClientDisconnect); ok && g.daveSession != nil {
				g.daveSession.RemoveUser(godave.UserID(d.UserID.String()))
			}

		case voice.OpcodeDavePrepareTransition:
			if d, ok := msg.D.(voice.GatewayMessageDataDaveProtocolPrepareTransition); ok {
				if d.ProtocolVersion == 0 {
					g.daveProtocolVersion.Store(0)
				}
				if g.daveSession != nil {
					g.daveSession.OnDavePrepareTransition(d.TransitionID, d.ProtocolVersion)
				}
			}

		case voice.OpcodeDaveExecuteTransition:
			if d, ok := msg.D.(voice.GatewayMessageDataDaveProtocolExecuteTransition); ok && g.daveSession != nil {
				g.daveSession.OnDaveExecuteTransition(d.TransitionID)
			}

		case voice.OpcodeDavePrepareEpoch:
			if d, ok := msg.D.(voice.GatewayMessageDataDaveProtocolPrepareEpoch); ok {
				g.daveProtocolVersion.Store(int32(d.ProtocolVersion))
				if g.daveSession != nil {
					g.daveSession.OnDavePrepareEpoch(d.Epoch, d.ProtocolVersion)
				}
			}

		case voice.OpcodeDaveMLSExternalSenderPackage:
			if d, ok := msg.D.(voice.GatewayMessageDataDaveMLSExternalSenderPackage); ok && g.daveSession != nil {
				g.daveSession.OnDaveMLSExternalSenderPackage(d)
			}

		case voice.OpcodeDaveMLSProposals:
			if d, ok := msg.D.(voice.GatewayMessageDataDaveMLSProposals); ok && g.daveSession != nil {
				g.daveSession.OnDaveMLSProposals(d)
			}

		case voice.OpcodeDaveMLSPrepareCommitTransition:
			if d, ok := msg.D.(voice.GatewayMessageDataDaveMLSAnnounceCommitTransition); ok && g.daveSession != nil {
				g.daveSession.OnDaveMLSPrepareCommitTransition(d.TransitionID, d.CommitMessage)
			}

		case voice.OpcodeDaveMLSWelcome:
			if d, ok := msg.D.(voice.GatewayMessageDataDaveMLSWelcome); ok && g.daveSession != nil {
				g.daveSession.OnDaveMLSWelcome(d.TransitionID, d.WelcomeMessage)
			}
		}

		if g.eventHandlerFunc != nil {
			g.eventHandlerFunc(g, msg.Op, msg.Seq, msg.D)
		}
	}
}

func (g *reliableVoiceGateway) parseMessage(mt int, r io.Reader) (voice.GatewayMessage, bool, error) {
	var msg voice.GatewayMessage
	switch mt {
	case websocket.TextMessage:
		raw, err := io.ReadAll(r)
		if err != nil {
			return voice.GatewayMessage{}, false, fmt.Errorf("read voice gateway text message: %w", err)
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			return voice.GatewayMessage{}, false, err
		}
		// Voice Gateway v8 uses top-level "seq" (not main gateway's "s").
		var env struct {
			Seq *int `json:"seq"`
		}
		if err := json.Unmarshal(raw, &env); err == nil && env.Seq != nil {
			msg.Seq = *env.Seq
			return msg, true, nil
		}
		return msg, false, nil

	case websocket.BinaryMessage:
		raw, err := io.ReadAll(r)
		if err != nil {
			return voice.GatewayMessage{}, false, fmt.Errorf("read voice gateway binary message: %w", err)
		}
		if err := msg.UnmarshalBinary(bytes.NewReader(raw)); err != nil {
			return voice.GatewayMessage{}, false, err
		}
		return msg, true, nil

	default:
		return voice.GatewayMessage{}, false, fmt.Errorf("unsupported voice gateway message type: %d", mt)
	}
}
