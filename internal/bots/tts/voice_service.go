package tts

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/liria24/bots/internal/platform/appemoji"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

// VoicePrefStore is the minimal subset of Store needed for voice preference resolution.
type VoicePrefStore interface {
	GetTTSGuildSettings(ctx context.Context, guildID string) (store.TTSGuildSettings, error)
	GetTTSUserPref(ctx context.Context, guildID, userID string) (*store.TTSUserPref, error)
	ResolveTTSUserPref(ctx context.Context, guildID, userID string) (*store.TTSUserPref, error)
	ListGuildUserPrefs(ctx context.Context, guildID string) ([]store.TTSUserPref, error)
	InsertTTSUserPrefIfAbsent(ctx context.Context, pref store.TTSUserPref) (bool, error)
	UpsertTTSUserPref(ctx context.Context, pref store.TTSUserPref) error
}

// applyUserProviderSwitch resets voice/style to targetProvider defaults, normalizes pitch
// onto the target provider's native scale, and clears AlphaScale when leaving Open JTalk.
func applyUserProviderSwitch(prefGuildID, userID string, current speech.SynthesisRequest, targetProvider string) store.TTSUserPref {
	normPitch := speech.NormalizePitchToScale(current.Provider, current.PitchScale)
	newPref := store.TTSUserPref{
		GuildID:    prefGuildID,
		UserID:     userID,
		Provider:   targetProvider,
		SpeedScale: current.SpeedScale,
		PitchScale: speech.DenormalizePitchFromScale(targetProvider, normPitch),
		StyleID:    speech.DefaultStyleID,
	}
	switch targetProvider {
	case speech.ProviderOpenJTalk:
		newPref.VoiceID = speech.DefaultOpenJTalkVoiceID
	case speech.ProviderChibi:
		newPref.VoiceID = speech.DefaultChibiVoiceID
	}
	return newPref
}

// applyGuildProviderSwitch switches the guild's default provider while preserving existing
// valid DefaultVoiceID / StyleID values for the target provider.
func applyGuildProviderSwitch(cfg *store.TTSGuildSettings, targetProvider string) {
	cfg.DefaultProvider = targetProvider
	switch targetProvider {
	case speech.ProviderOpenJTalk:
		if _, ok := speech.LookupOpenJTalkVoice(cfg.DefaultVoiceID); !ok {
			cfg.DefaultVoiceID = speech.DefaultOpenJTalkVoiceID
		}
	case speech.ProviderChibi:
		if _, ok := speech.LookupChibiVoice(cfg.DefaultVoiceID); !ok {
			cfg.DefaultVoiceID = speech.DefaultChibiVoiceID
		}
	case speech.ProviderVoicevox:
		if cfg.StyleID < 0 {
			cfg.StyleID = speech.DefaultStyleID
		}
	}
}

func (b *Bot) defaultGuildSettings(guildID string) store.TTSGuildSettings {
	return store.TTSGuildSettings{
		GuildID:             guildID,
		DefaultProvider:     speech.ProviderOpenJTalk,
		DefaultVoiceID:      speech.DefaultOpenJTalkVoiceID,
		AutoAssignOpenJTalk: false,
		StyleID:             speech.DefaultStyleID,
		SpeedScale:          1.0,
		VolumePercent:       speech.DefaultVolumePercent,
		MaxChars:            speech.DefaultMaxChunkRunes,
		AutoReadTextInVoice: true,
		ReadVCMembersOnly:   false,
		AllowMemberDict:     true,
	}
}

func (b *Bot) resolveUserSynthesisRequest(ctx context.Context, guildID, userID string) (speech.SynthesisRequest, store.TTSGuildSettings, string, error) {
	guildCfg := b.defaultGuildSettings(guildID)
	if b.store != nil {
		loaded, err := b.settingsCache.GetGuildSettings(ctx, b.store, guildID)
		if err != nil {
			return speech.NormalizeRequest(speech.SynthesisRequest{
				Provider:      guildCfg.DefaultProvider,
				VoiceID:       guildCfg.DefaultVoiceID,
				SpeedScale:    guildCfg.SpeedScale,
				VolumePercent: guildCfg.VolumePercent,
			}), guildCfg, "guild_default", err
		}
		guildCfg = loaded

		pref, err := b.settingsCache.ResolveUserPref(ctx, b.store, guildID, userID)
		if err != nil {
			return b.resolveGuildDefaultRequest(guildCfg), guildCfg, "guild_default", err
		}
		if pref != nil {
			if pref.IsAuto {
				if !guildCfg.AutoAssignOpenJTalk {
					return b.resolveGuildDefaultRequest(guildCfg), guildCfg, "guild_default", nil
				}
				req := speech.NormalizeRequest(speech.SynthesisRequest{
					Provider:      pref.Provider,
					VoiceID:       pref.VoiceID,
					StyleID:       pref.StyleID,
					SpeedScale:    pref.SpeedScale,
					PitchScale:    pref.PitchScale,
					AlphaScale:    pref.AlphaScale,
					VolumePercent: guildCfg.VolumePercent,
				})
				return req, guildCfg, "guild_auto_assigned", nil
			}
			source := "global_pref"
			if pref.GuildID != "" {
				source = "guild_override"
			}
			req := speech.NormalizeRequest(speech.SynthesisRequest{
				Provider:      pref.Provider,
				VoiceID:       pref.VoiceID,
				StyleID:       pref.StyleID,
				SpeedScale:    pref.SpeedScale,
				PitchScale:    pref.PitchScale,
				AlphaScale:    pref.AlphaScale,
				VolumePercent: guildCfg.VolumePercent,
			})
			return req, guildCfg, source, nil
		}
	}

	req := b.resolveGuildDefaultRequest(guildCfg)
	source := "guild_default"
	if guildCfg.AutoAssignOpenJTalk {
		source = "guild_auto_pending"
	}
	return req, guildCfg, source, nil
}

func (b *Bot) resolveOrAssignUserSynthesisRequest(ctx context.Context, guildID, userID string) (speech.SynthesisRequest, store.TTSGuildSettings, string, error) {
	req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
	if err != nil || source != "guild_auto_pending" || b.store == nil {
		return req, guildCfg, source, err
	}
	return b.assignRandomUserVoice(ctx, guildID, userID, guildCfg)
}

func (b *Bot) buildGuildUsageCounts(ctx context.Context, guildID string) map[speech.RandomVoiceCandidate]int {
	counts := make(map[speech.RandomVoiceCandidate]int)
	if b.store == nil {
		return counts
	}
	prefs, err := b.store.ListGuildUserPrefs(ctx, guildID)
	if err != nil {
		return counts
	}
	for _, p := range prefs {
		c := speech.RandomVoiceCandidate{
			Provider:   p.Provider,
			VoiceID:    p.VoiceID,
			StyleID:    p.StyleID,
			PitchScale: p.PitchScale,
		}
		if p.Provider == speech.ProviderVoicevox {
			c.VoiceID = ""
			c.PitchScale = speech.ClampVoicevoxPitch(c.PitchScale)
		} else {
			c.StyleID = 0
		}
		counts[c]++
	}
	return counts
}

func (b *Bot) assignRandomUserVoice(ctx context.Context, guildID, userID string, guildCfg store.TTSGuildSettings) (speech.SynthesisRequest, store.TTSGuildSettings, string, error) {
	pool := speech.RandomVoicePool(guildCfg.DefaultProvider, b.catalog)
	counts := b.buildGuildUsageCounts(ctx, guildID)
	pick, ok := speech.PickRandomVoiceCandidate(pool, counts, nil, nil)
	if !ok {
		return b.resolveGuildDefaultRequest(guildCfg), guildCfg, "guild_default", nil
	}

	styleID := speech.DefaultStyleID
	voiceID := pick.VoiceID
	if pick.Provider == speech.ProviderVoicevox {
		styleID = pick.StyleID
		voiceID = ""
	}
	newPref := store.TTSUserPref{
		GuildID:    guildID,
		UserID:     userID,
		Provider:   pick.Provider,
		VoiceID:    voiceID,
		StyleID:    styleID,
		SpeedScale: guildCfg.SpeedScale,
		PitchScale: pick.PitchScale,
		IsAuto:     true,
	}
	if _, err := b.store.InsertTTSUserPrefIfAbsent(ctx, newPref); err != nil {
		b.logger.Warn("failed to persist lazy random voice assignment",
			slog.String("guild_id", guildID),
			slog.String("user_id", userID),
			slog.Any("err", err),
		)
		return b.resolveGuildDefaultRequest(guildCfg), guildCfg, "guild_default", nil
	}
	b.invalidateUserPref(guildID, userID)
	return b.resolveUserSynthesisRequest(ctx, guildID, userID)
}

func (b *Bot) rerollUserRandomVoice(ctx context.Context, guildID, userID string) (speech.SynthesisRequest, store.TTSGuildSettings, string, string, error) {
	curReq, guildCfg, _, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
	if err != nil {
		return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", err
	}
	pool := speech.RandomVoicePool(guildCfg.DefaultProvider, b.catalog)
	counts := b.buildGuildUsageCounts(ctx, guildID)
	exclude := speech.RandomVoiceCandidate{
		Provider:   curReq.Provider,
		VoiceID:    curReq.VoiceID,
		StyleID:    curReq.StyleID,
		PitchScale: curReq.PitchScale,
	}
	if curReq.Provider == speech.ProviderVoicevox {
		exclude.VoiceID = ""
	} else {
		exclude.StyleID = 0
	}
	pick, ok := speech.PickRandomVoiceCandidate(pool, counts, &exclude, nil)
	if !ok {
		return curReq, guildCfg, "guild_default", "⚠️ 抽選できる声が見つかりませんでした。", nil
	}

	styleID := speech.DefaultStyleID
	voiceID := pick.VoiceID
	if pick.Provider == speech.ProviderVoicevox {
		styleID = pick.StyleID
		voiceID = ""
	}

	isAuto := false
	if guildCfg.AutoAssignOpenJTalk {
		globalPref, gErr := b.store.GetTTSUserPref(ctx, "", userID)
		if gErr == nil && (globalPref == nil || globalPref.IsAuto) {
			isAuto = true
		}
	}

	if err := b.store.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID:    guildID,
		UserID:     userID,
		Provider:   pick.Provider,
		VoiceID:    voiceID,
		StyleID:    styleID,
		SpeedScale: curReq.SpeedScale,
		PitchScale: pick.PitchScale,
		IsAuto:     isAuto,
	}); err != nil {
		return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", err
	}
	b.invalidateUserPref(guildID, userID)
	updatedReq, updatedCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildID, userID)
	if err != nil {
		return speech.SynthesisRequest{}, store.TTSGuildSettings{}, "", "", err
	}
	label := b.formatVoiceLabel(updatedReq.Provider, updatedReq.VoiceID, updatedReq.StyleID)
	dice := b.emojis.Markdown(appemoji.EmojiTTSDice, "🎲")
	notice := fmt.Sprintf("%s ボイスを引き直しました: **%s**", dice, label)
	return updatedReq, updatedCfg, newSource, notice, nil
}

func (b *Bot) resolveGuildDefaultRequest(guildCfg store.TTSGuildSettings) speech.SynthesisRequest {
	switch guildCfg.DefaultProvider {
	case speech.ProviderVoicevox:
		return speech.NormalizeRequest(speech.SynthesisRequest{
			Provider:      speech.ProviderVoicevox,
			StyleID:       guildCfg.StyleID,
			SpeedScale:    guildCfg.SpeedScale,
			VolumePercent: guildCfg.VolumePercent,
		})
	case speech.ProviderChibi:
		voiceID := guildCfg.DefaultVoiceID
		if _, ok := speech.LookupChibiVoice(voiceID); !ok {
			voiceID = speech.DefaultChibiVoiceID
		}
		return speech.NormalizeRequest(speech.SynthesisRequest{
			Provider:      speech.ProviderChibi,
			VoiceID:       voiceID,
			SpeedScale:    guildCfg.SpeedScale,
			VolumePercent: guildCfg.VolumePercent,
		})
	default:
		return speech.NormalizeRequest(speech.SynthesisRequest{
			Provider:      speech.ProviderOpenJTalk,
			VoiceID:       guildCfg.DefaultVoiceID,
			SpeedScale:    guildCfg.SpeedScale,
			VolumePercent: guildCfg.VolumePercent,
		})
	}
}
