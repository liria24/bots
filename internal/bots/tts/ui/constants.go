package ui

const (
	AccentColor      = 0x22C55E
	MutedAccentColor = 0x64748B
	TelemetryAccent  = 0x3B82F6
	DictPageSize     = 8

	TelemetryWindowCurrent = "current"
	TelemetryWindow24h     = "24h"
	TelemetryWindow7d      = "7d"

	CustomIDJoinSkip         = "tts:join:skip"
	CustomIDJoinSkipAll      = "tts:join:skip_all"
	CustomIDJoinLeave        = "tts:join:leave"
	CustomIDJoinOpenVoice    = "tts:join:open_voice"
	CustomIDJoinOpenDict     = "tts:join:open_dict"
	CustomIDJoinOpenSettings = "tts:join:open_settings"
	CustomIDJoinOpenHelp     = "tts:join:open_help"

	CustomIDVoiceSelect         = "tts:voice:select"
	CustomIDVoiceSelectSpeaker  = "tts:voice:select_speaker"
	CustomIDVoiceSelectProvider = "tts:voice:select_provider"
	CustomIDVoiceEdit           = "tts:voice:edit"
	CustomIDVoiceReroll         = "tts:voice:reroll"
	CustomIDVoiceToggleProvider = "tts:voice:toggle_provider"
	CustomIDVoiceResetGuild     = "tts:voice:reset:guild"
	CustomIDVoiceResetGlobal    = "tts:voice:reset:global"
	CustomIDVoiceResetAll       = "tts:voice:reset:all"

	CustomIDDictPagePrefix    = "tts:dict:page:"
	CustomIDDictAddPrefix     = "tts:dict:add:"
	CustomIDDictRemovePrefix  = "tts:dict:remove:"
	CustomIDDictRefreshPrefix = "tts:dict:refresh:"

	CustomIDSettingsSelectVoice    = "tts:settings:select_voice"
	CustomIDSettingsSelectSpeaker  = "tts:settings:select_speaker"
	CustomIDSettingsSelectProvider = "tts:settings:select_provider"
	CustomIDSettingsEdit           = "tts:settings:edit"
	CustomIDSettingsToggleProvider = "tts:settings:toggle_provider"
	CustomIDSettingsOpenProfile    = "tts:settings:open_profile"

	CustomIDTelemetryWindowCurrent = "tts:telemetry:win:current"
	CustomIDTelemetryWindow24h     = "tts:telemetry:win:24h"
	CustomIDTelemetryWindow7d      = "tts:telemetry:win:7d"
	CustomIDTelemetryRefreshPrefix = "tts:telemetry:refresh:"

	CustomIDModalVoiceEdit        = "tts:modal:voice_edit"
	CustomIDModalSettingsEdit     = "tts:modal:settings_edit"
	CustomIDModalDictAddPrefix    = "tts:modal:dict_add:"
	CustomIDModalDictRemovePrefix = "tts:modal:dict_remove:"
)

// GuildSettingsView carries guild TTS settings for pure card/modal rendering.
type GuildSettingsView struct {
	DefaultProvider     string
	DefaultVoiceID      string
	AutoAssignOpenJTalk bool
	StyleID             int
	SpeedScale          float64
	VolumePercent       int
	AutoReadTextInVoice bool
	ReadVCMembersOnly   bool
	AllowMemberDict     bool
}

// DictEntryView carries a dictionary rule for pure list rendering.
type DictEntryView struct {
	EntryID     int64
	Pattern     string
	IsRegex     bool
	Replacement string
	Priority    int
}
