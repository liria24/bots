package speech

import (
	"encoding/binary"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/voice"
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

func defaultPlaybackTimeout(opusBlob []byte) time.Duration {
	frames := CountLE32OpusFrames(opusBlob)
	return time.Duration(frames)*voice.OpusFrameSizeMs*time.Millisecond + 15*time.Second
}
