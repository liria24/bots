package appemoji

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

// RestClient abstracts the Discord Application Emoji REST endpoints used by Registry.
type RestClient interface {
	GetApplicationEmojis(applicationID snowflake.ID, opts ...rest.RequestOpt) ([]discord.Emoji, error)
	CreateApplicationEmoji(applicationID snowflake.ID, emojiCreate discord.EmojiCreate, opts ...rest.RequestOpt) (*discord.Emoji, error)
}

// Registry caches Discord Application Emojis by lowercase name and falls back cleanly
// to Unicode emojis when unsynced or nil.
type Registry struct {
	logger *slog.Logger

	mu     sync.RWMutex
	byName map[string]discord.Emoji
}

// NewRegistry creates an empty Application Emoji Registry.
func NewRegistry(logger *slog.Logger) *Registry {
	if logger == nil {
		logger = slog.Default()
	}
	return &Registry{
		logger: logger.With(slog.String("component", "appemoji")),
		byName: make(map[string]discord.Emoji),
	}
}

// Sync fetches existing Application Emojis and creates any missing emojis from specs.
// Existing emojis are never overwritten. Per-emoji creation failures are logged and skipped
// so startup always remains non-fatal.
func (r *Registry) Sync(ctx context.Context, rc RestClient, appID snowflake.ID, specs []Spec) error {
	if r == nil || rc == nil || appID == 0 {
		return nil
	}
	existing, err := rc.GetApplicationEmojis(appID, rest.WithCtx(ctx))
	if err != nil {
		r.logger.Warn("failed to fetch application emojis; using Unicode fallbacks",
			slog.String("app_id", appID.String()),
			slog.Any("err", err),
		)
		return err
	}

	next := make(map[string]discord.Emoji, len(existing)+len(specs))
	for _, e := range existing {
		key := strings.ToLower(strings.TrimSpace(e.Name))
		if key != "" && e.ID != 0 {
			next[key] = e
		}
	}

	for _, spec := range specs {
		key := strings.ToLower(strings.TrimSpace(spec.Name))
		if key == "" || len(spec.PNG) == 0 {
			continue
		}
		if _, exists := next[key]; exists {
			continue
		}
		icon, err := discord.NewIcon(discord.IconTypePNG, bytes.NewReader(spec.PNG))
		if err != nil {
			r.logger.Warn("failed to encode application emoji icon",
				slog.String("emoji", spec.Name),
				slog.Any("err", err),
			)
			continue
		}
		created, err := rc.CreateApplicationEmoji(appID, discord.EmojiCreate{
			Name:  spec.Name,
			Image: *icon,
		}, rest.WithCtx(ctx))
		if err != nil {
			r.logger.Warn("failed to create application emoji",
				slog.String("emoji", spec.Name),
				slog.Any("err", err),
			)
			continue
		}
		if created != nil && created.ID != 0 {
			next[key] = *created
			r.logger.Info("registered application emoji",
				slog.String("emoji", created.Name),
				slog.String("emoji_id", created.ID.String()),
			)
		}
	}

	r.mu.Lock()
	r.byName = next
	r.mu.Unlock()
	return nil
}

// ComponentEmoji returns the synced custom ComponentEmoji or a Unicode fallback.
// Safe to call on a nil *Registry.
func (r *Registry) ComponentEmoji(name, fallbackUnicode string) discord.ComponentEmoji {
	if r != nil {
		key := strings.ToLower(strings.TrimSpace(name))
		r.mu.RLock()
		e, ok := r.byName[key]
		r.mu.RUnlock()
		if ok && e.ID != 0 {
			ce := discord.NewCustomComponentEmoji(e.ID).WithAnimated(e.Animated)
			ce.Name = e.Name
			return ce
		}
	}
	return discord.NewComponentEmoji(fallbackUnicode)
}

// Markdown returns the Discord mention syntax (<:name:id>) for a synced custom emoji,
// or fallbackUnicode when absent. Safe to call on a nil *Registry.
func (r *Registry) Markdown(name, fallbackUnicode string) string {
	if r != nil {
		key := strings.ToLower(strings.TrimSpace(name))
		r.mu.RLock()
		e, ok := r.byName[key]
		r.mu.RUnlock()
		if ok && e.ID != 0 {
			return e.Mention()
		}
	}
	return fallbackUnicode
}
