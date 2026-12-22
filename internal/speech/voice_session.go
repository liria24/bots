package speech

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
)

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

// SessionSnapshot captures the persistent coordinates of an active guild VC session.
type SessionSnapshot struct {
	GuildID        snowflake.ID
	VoiceChannelID snowflake.ID
	TextChannelID  snowflake.ID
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

	mu            sync.Mutex
	conn          voice.Conn
	stream        *sessionOpusProvider
	workerDone    chan struct{}
	synthCancel   context.CancelFunc
	moveCancel    context.CancelFunc
	voiceEndpoint string
	voiceToken    string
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
