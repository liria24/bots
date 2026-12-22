package tts

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	ttsui "github.com/liria24/bots/internal/bots/tts/ui"
	"github.com/liria24/bots/internal/platform/store"
	"github.com/liria24/bots/internal/speech"
)

func (b *Bot) handleVoiceEditOpen(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	userStr := e.User().ID.String()
	req, _, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
	if err != nil {
		b.logger.Error("failed to load voice pref for modal", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	scope := "global"
	if source == "guild_override" {
		scope = "guild"
	}
	voiceOpts := b.buildVoiceSelectOptions(req.Provider, req.VoiceID, req.StyleID)
	_ = e.Modal(ttsui.BuildVoiceEditModal(req, scope, voiceOpts))
}

func (b *Bot) handleVoiceReroll(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	userStr := e.User().ID.String()
	updatedReq, guildCfg, newSource, notice, err := b.rerollUserRandomVoice(ctx, guildStr, userStr)
	if err != nil {
		b.logger.Error("failed to reroll random voice", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericSave)
		return
	}
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildVoiceCardForRequest(updatedReq, guildCfg, newSource, e.User().EffectiveAvatarURL(), notice)...))
}

func (b *Bot) handleVoiceToggleProvider(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b.switchUserProviderFromComponent(ctx, e, "", true)
}

func (b *Bot) handleVoiceSelectProvider(e *events.ComponentInteractionCreate) {
	d, ok := e.Data.(discord.StringSelectMenuInteractionData)
	if !ok || len(d.Values) == 0 {
		return
	}
	value := d.Values[0]
	if !isValidProvider(value) {
		b.replyComponentEphemeral(e, "⚠️ 無効な読み上げエンジンです。")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b.switchUserProviderFromComponent(ctx, e, value, false)
}

func (b *Bot) switchUserProviderFromComponent(ctx context.Context, e *events.ComponentInteractionCreate, target string, toggleNext bool) {
	guildStr := e.GuildID().String()
	userStr := e.User().ID.String()
	req, _, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
	if err != nil {
		b.logger.Error("failed to load voice pref for provider switch", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	prefGuildID := ""
	if source == "guild_override" {
		prefGuildID = guildStr
	}
	if toggleNext {
		target = ttsui.NextProvider(req.Provider)
	}
	newPref := applyUserProviderSwitch(prefGuildID, userStr, req, target)
	if err := b.store.UpsertTTSUserPref(ctx, newPref); err != nil {
		b.logger.Error("failed to switch user provider", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericSave)
		return
	}
	b.invalidateUserPref(newPref.GuildID, userStr)
	notice := fmt.Sprintf("✅ エンジンを `%s` に切り替えました。", ttsui.FormatProviderName(newPref.Provider))
	updatedReq, guildCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
	if err != nil {
		b.replyComponentEphemeral(e, notice)
		return
	}
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildVoiceCardForRequest(updatedReq, guildCfg, newSource, e.User().EffectiveAvatarURL(), notice)...))
}

func (b *Bot) handleVoiceReset(e *events.ComponentInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	customID, _ := componentCustomID(e)
	scope := "all"
	if customID == ttsui.CustomIDVoiceResetGuild {
		scope = "guild"
	} else if customID == ttsui.CustomIDVoiceResetGlobal {
		scope = "global"
	}
	guildStr := e.GuildID().String()
	userStr := e.User().ID.String()
	notice, err := b.resetUserVoicePref(ctx, guildStr, userStr, scope)
	if err != nil {
		b.logger.Error("failed to reset voice pref from component", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericDelete)
		return
	}
	req, guildCfg, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
	if err != nil {
		b.replyComponentEphemeral(e, notice)
		return
	}
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildVoiceCardForRequest(req, guildCfg, source, e.User().EffectiveAvatarURL(), notice)...))
}

func (b *Bot) handleVoiceSelectVoice(e *events.ComponentInteractionCreate) {
	d, ok := e.Data.(discord.StringSelectMenuInteractionData)
	if !ok || len(d.Values) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	userStr := e.User().ID.String()
	req, _, source, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
	if err != nil {
		b.logger.Error("failed to load voice pref for select", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericLoad)
		return
	}
	targetProvider := req.Provider
	if d.CustomID() == ttsui.CustomIDVoiceSelectSpeaker {
		targetProvider = speech.ProviderVoicevox
	}
	voiceID, styleID, voiceLabel, err := b.parseVoiceSelection(targetProvider, d.Values[0])
	if err != nil {
		b.replyComponentEphemeral(e, "⚠️ "+err.Error())
		return
	}
	prefGuildID := ""
	if source == "guild_override" {
		prefGuildID = guildStr
	}
	pitch := req.PitchScale
	alpha := req.AlphaScale
	if targetProvider != req.Provider {
		normPitch := speech.NormalizePitchToScale(req.Provider, req.PitchScale)
		pitch = speech.DenormalizePitchFromScale(targetProvider, normPitch)
		if targetProvider != speech.ProviderOpenJTalk {
			alpha = nil
		}
	}
	if err := b.store.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID:    prefGuildID,
		UserID:     userStr,
		Provider:   targetProvider,
		VoiceID:    voiceID,
		StyleID:    styleID,
		SpeedScale: req.SpeedScale,
		PitchScale: pitch,
		AlphaScale: alpha,
	}); err != nil {
		b.logger.Error("failed to save voice pref from select", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyComponentEphemeral(e, errMsgGenericSave)
		return
	}
	b.invalidateUserPref(prefGuildID, userStr)
	notice := fmt.Sprintf("✅ 声を **%s** に変更しました。", voiceLabel)
	updatedReq, guildCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
	if err != nil {
		b.replyComponentEphemeral(e, notice)
		return
	}
	_ = e.UpdateMessage(discord.NewMessageUpdateV2(b.buildVoiceCardForRequest(updatedReq, guildCfg, newSource, e.User().EffectiveAvatarURL(), notice)...))
}

func (b *Bot) handleVoiceEditModalSubmit(e *events.ModalSubmitInteractionCreate) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	guildStr := e.GuildID().String()
	userStr := e.User().ID.String()

	req, _, _, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
	if err != nil {
		b.logger.Error("failed to load voice pref on modal submit", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyModalEphemeral(e, errMsgGenericLoad)
		return
	}

	targetProvider := req.Provider
	if prov, ok := e.Data.OptRadioGroupValue("provider"); ok {
		if !isValidProvider(prov) {
			b.replyModalEphemeral(e, "⚠️ 無効な読み上げエンジンです。")
			return
		}
		targetProvider = prov
	}

	voiceID := req.VoiceID
	styleID := req.StyleID
	alphaOpt := req.AlphaScale
	nativePitch := req.PitchScale
	if targetProvider != req.Provider {
		switched := applyUserProviderSwitch("", userStr, req, targetProvider)
		voiceID = switched.VoiceID
		styleID = switched.StyleID
		nativePitch = switched.PitchScale
		if targetProvider != speech.ProviderOpenJTalk {
			alphaOpt = nil
		}
	}

	if vals, ok := e.Data.OptStringValues("voice"); ok && len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
		if targetProvider == req.Provider {
			vID, sID, _, parseErr := b.parseVoiceSelection(targetProvider, strings.TrimSpace(vals[0]))
			if parseErr != nil {
				b.replyModalEphemeral(e, "⚠️ "+parseErr.Error())
				return
			}
			voiceID = vID
			styleID = sID
		}
	}

	speedRaw := strings.TrimSpace(e.Data.Text("speed"))
	speed, err := strconv.ParseFloat(speedRaw, 64)
	if err != nil || !isFiniteFloat(speed) || speed < speech.MinSpeedScale || speed > speech.MaxSpeedScale {
		b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 読み上げ速度は `%.2f` 〜 `%.2f` の数値で入力してください。", speech.MinSpeedScale, speech.MaxSpeedScale))
		return
	}

	pitchRaw := strings.TrimSpace(e.Data.Text("pitch"))
	normPitch, err := strconv.ParseFloat(pitchRaw, 64)
	if err != nil || !isFiniteFloat(normPitch) || normPitch < speech.MinNormalizedPitch || normPitch > speech.MaxNormalizedPitch {
		b.replyModalEphemeral(e, fmt.Sprintf("⚠️ 声の高さは `%.1f` 〜 `+%.1f` の数値で入力してください。", speech.MinNormalizedPitch, speech.MaxNormalizedPitch))
		return
	}
	nativePitch = speech.DenormalizePitchFromScale(targetProvider, normPitch)

	pitch, alphaPtr, err := validateVoiceSetParams(targetProvider, &nativePitch, alphaOpt)
	if err != nil {
		b.replyModalEphemeral(e, "⚠️ "+err.Error())
		return
	}

	scope := "global"
	if sc, ok := e.Data.OptRadioGroupValue("scope"); ok && sc == "guild" {
		scope = "guild"
	}
	prefGuildID := ""
	scopeLabel := "全サーバー共通"
	if scope == "guild" {
		prefGuildID = guildStr
		scopeLabel = "このサーバー限定"
	}

	if err := b.store.UpsertTTSUserPref(ctx, store.TTSUserPref{
		GuildID:    prefGuildID,
		UserID:     userStr,
		Provider:   targetProvider,
		VoiceID:    voiceID,
		StyleID:    styleID,
		SpeedScale: speed,
		PitchScale: pitch,
		AlphaScale: alphaPtr,
		IsAuto:     false,
	}); err != nil {
		b.logger.Error("failed to save voice pref from modal", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", err))
		b.replyModalEphemeral(e, errMsgGenericSave)
		return
	}
	b.invalidateUserPref(prefGuildID, userStr)
	// Switching back to "global" clears any manual guild override so the new global pref takes effect here immediately.
	if scope == "global" {
		if _, delErr := b.store.DeleteTTSUserPref(ctx, guildStr, userStr); delErr != nil {
			b.logger.Warn("failed to clear guild voice override when switching to global", slog.String("guild_id", guildStr), slog.String("user_id", userStr), slog.Any("err", delErr))
		}
		b.invalidateUserPref(guildStr, userStr)
	}

	updatedReq, guildCfg, newSource, err := b.resolveUserSynthesisRequest(ctx, guildStr, userStr)
	if err != nil {
		b.replyModalEphemeral(e, fmt.Sprintf("✅ ボイス設定を保存しました（%s）。", scopeLabel))
		return
	}
	notice := fmt.Sprintf("✅ ボイス設定を保存しました（%s）", scopeLabel)
	b.respondModalCardUpdate(e, b.buildVoiceCardForRequest(updatedReq, guildCfg, newSource, e.User().EffectiveAvatarURL(), notice))
}
