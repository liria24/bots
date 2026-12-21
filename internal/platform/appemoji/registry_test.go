package appemoji

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

type fakeEmojiRest struct {
	mu       sync.Mutex
	existing []discord.Emoji
	created  []discord.EmojiCreate
	failName string
	nextID   snowflake.ID
}

func (f *fakeEmojiRest) GetApplicationEmojis(_ snowflake.ID, _ ...rest.RequestOpt) ([]discord.Emoji, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]discord.Emoji, len(f.existing))
	copy(out, f.existing)
	return out, nil
}

func (f *fakeEmojiRest) CreateApplicationEmoji(_ snowflake.ID, ec discord.EmojiCreate, _ ...rest.RequestOpt) (*discord.Emoji, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failName != "" && ec.Name == f.failName {
		return nil, errors.New("simulated create error")
	}
	f.created = append(f.created, ec)
	f.nextID++
	e := discord.Emoji{
		ID:   f.nextID,
		Name: ec.Name,
	}
	f.existing = append(f.existing, e)
	return &e, nil
}

func TestGeneratedIconPNGsValid(t *testing.T) {
	all := append(TTSSpecs(), VRCItemsSpecs()...)
	seen := make(map[string]bool)
	for _, spec := range all {
		if spec.Name == "" || seen[spec.Name] {
			t.Fatalf("invalid or duplicate spec name %q", spec.Name)
		}
		seen[spec.Name] = true
		if len(spec.PNG) == 0 || len(spec.PNG) >= 64*1024 {
			t.Fatalf("spec %s PNG size out of bounds: %d bytes", spec.Name, len(spec.PNG))
		}
		img, err := png.Decode(bytes.NewReader(spec.PNG))
		if err != nil {
			t.Fatalf("spec %s PNG decode failed: %v", spec.Name, err)
		}
		b := img.Bounds()
		if b.Dx() != 64 || b.Dy() != 64 {
			t.Fatalf("spec %s expected 64x64, got %dx%d", spec.Name, b.Dx(), b.Dy())
		}
	}
}

func TestRegistrySyncIdempotentAndNonFatalAndFallback(t *testing.T) {
	var nilReg *Registry
	if got := nilReg.Markdown(EmojiTTSDice, "🎲"); got != "🎲" {
		t.Fatalf("expected nil registry markdown fallback, got %q", got)
	}
	if ce := nilReg.ComponentEmoji(EmojiTTSDice, "🎲"); ce.ID != 0 || ce.Name != "🎲" {
		t.Fatalf("expected nil registry component emoji fallback, got %+v", ce)
	}

	fake := &fakeEmojiRest{
		existing: []discord.Emoji{
			{ID: 100, Name: EmojiTTSOpenJTalk},
		},
		failName: EmojiTTSChibi,
		nextID:   200,
	}
	reg := NewRegistry(nil)
	ctx := context.Background()

	if err := reg.Sync(ctx, fake, 999, TTSSpecs()); err != nil {
		t.Fatalf("expected partial create failure to be non-fatal, got %v", err)
	}
	// Open JTalk was already present (not recreated); Chibi failed; Voicevox & Dice created.
	if len(fake.created) != 2 {
		t.Fatalf("expected 2 created emojis, got %d", len(fake.created))
	}
	if ce := reg.ComponentEmoji(EmojiTTSOpenJTalk, "🌊"); ce.ID != 100 || ce.Name != EmojiTTSOpenJTalk {
		t.Fatalf("expected existing emoji retained, got %+v", ce)
	}
	if ce := reg.ComponentEmoji(EmojiTTSChibi, "✨"); ce.ID != 0 || ce.Name != "✨" {
		t.Fatalf("expected failed emoji to fall back to Unicode, got %+v", ce)
	}
	if got := reg.Markdown(EmojiTTSDice, "🎲"); got != "<:tts_dice:202>" {
		t.Fatalf("expected synced mention <:tts_dice:202>, got %q", got)
	}

	// Second sync with failName cleared creates only Chibi (no duplicate creation).
	fake.failName = ""
	if err := reg.Sync(ctx, fake, 999, TTSSpecs()); err != nil {
		t.Fatalf("second sync failed: %v", err)
	}
	if len(fake.created) != 3 {
		t.Fatalf("expected only 1 additional emoji created on second sync (total 3), got %d", len(fake.created))
	}

	// Concurrent reads/syncs must stay race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = reg.ComponentEmoji(EmojiTTSVoicevox, "🗣️")
				_ = reg.Markdown(EmojiTTSDice, "🎲")
			}
		}()
	}
	wg.Wait()
}
