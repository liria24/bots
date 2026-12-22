package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// TTSGuildSettings holds per-guild TTS playback preferences in bots.db.
type TTSGuildSettings struct {
	GuildID             string
	DefaultProvider     string
	DefaultVoiceID      string
	AutoAssignOpenJTalk bool
	StyleID             int
	SpeedScale          float64
	VolumePercent       int
	MaxChars            int
	AutoReadTextInVoice bool
	ReadVCMembersOnly   bool
	AllowMemberDict     bool
	UpdatedAt           time.Time
}

// TTSUserPref holds per-user voice settings (global when GuildID == "", guild override otherwise).
type TTSUserPref struct {
	GuildID    string
	UserID     string
	Provider   string
	VoiceID    string
	StyleID    int
	SpeedScale float64
	PitchScale float64
	AlphaScale *float64
	IsAuto     bool
	UpdatedAt  time.Time
}

// TTSDictEntry holds a guild-scoped reading dictionary replacement rule.
type TTSDictEntry struct {
	GuildID     string
	EntryID     int64
	Pattern     string
	IsRegex     bool
	Replacement string
	Priority    int
	CreatedBy   string
	UpdatedAt   time.Time
}

// SpeakerCatalogEntry holds a cached VOICEVOX speaker style row synced from voicevox-go.
type SpeakerCatalogEntry struct {
	StyleID     int
	SpeakerName string
	StyleName   string
	SpeakerUUID string
	UpdatedAt   time.Time
}

// TTSActiveSession records an active VC session persisted across graceful restarts.
type TTSActiveSession struct {
	GuildID        string
	VoiceChannelID string
	TextChannelID  string
	SavedAt        time.Time
}

// TTSCatalogMeta records the last synced embedded voicevox-go speaker catalog metadata.
type TTSCatalogMeta struct {
	VVMTier        string
	BinFingerprint string
	SyncedAt       time.Time
}

func normalizeTTSGuildSettings(st *TTSGuildSettings) {
	st.DefaultProvider = cmp.Or(st.DefaultProvider, "openjtalk")
	st.DefaultVoiceID = cmp.Or(st.DefaultVoiceID, "mei_normal")
	if st.VolumePercent <= 0 {
		st.VolumePercent = 100
	}
	if st.MaxChars <= 0 {
		st.MaxChars = 90
	}
}

// GetTTSGuildSettings loads guild TTS settings, returning defaults if not explicitly configured.
func (s *Store) GetTTSGuildSettings(ctx context.Context, guildID string) (TTSGuildSettings, error) {
	def := TTSGuildSettings{
		GuildID:             guildID,
		DefaultProvider:     "openjtalk",
		DefaultVoiceID:      "mei_normal",
		AutoAssignOpenJTalk: false,
		StyleID:             3, // ずんだもん（ノーマル）
		SpeedScale:          1.0,
		VolumePercent:       100,
		MaxChars:            90,
		AutoReadTextInVoice: true,
		ReadVCMembersOnly:   false,
		AllowMemberDict:     true,
	}
	var st TTSGuildSettings
	var autoRead, autoAssign, readVCMembersOnly, allowMemberDict int
	var updatedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, default_provider, default_voice_id, auto_assign_openjtalk,
		        style_id, speed_scale, volume_percent, max_chars, auto_read_text_in_voice,
		        read_vc_members_only, allow_member_dict, updated_at
		 FROM tts_guild_settings
		 WHERE guild_id = ?;`,
		guildID,
	).Scan(
		&st.GuildID, &st.DefaultProvider, &st.DefaultVoiceID, &autoAssign,
		&st.StyleID, &st.SpeedScale, &st.VolumePercent, &st.MaxChars, &autoRead,
		&readVCMembersOnly, &allowMemberDict, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return TTSGuildSettings{}, fmt.Errorf("get tts guild settings: %w", err)
	}
	normalizeTTSGuildSettings(&st)
	st.AutoAssignOpenJTalk = autoAssign != 0
	st.AutoReadTextInVoice = autoRead != 0
	st.ReadVCMembersOnly = readVCMembersOnly != 0
	st.AllowMemberDict = allowMemberDict != 0
	st.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	return st, nil
}

// UpsertTTSGuildSettings saves guild TTS settings.
func (s *Store) UpsertTTSGuildSettings(ctx context.Context, st TTSGuildSettings) error {
	now := st.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	normalizeTTSGuildSettings(&st)
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_guild_settings
			   (guild_id, default_provider, default_voice_id, auto_assign_openjtalk,
			    style_id, speed_scale, volume_percent, max_chars, auto_read_text_in_voice,
			    read_vc_members_only, allow_member_dict, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id) DO UPDATE SET
			   default_provider = excluded.default_provider,
			   default_voice_id = excluded.default_voice_id,
			   auto_assign_openjtalk = excluded.auto_assign_openjtalk,
			   style_id = excluded.style_id,
			   speed_scale = excluded.speed_scale,
			   volume_percent = excluded.volume_percent,
			   max_chars = excluded.max_chars,
			   auto_read_text_in_voice = excluded.auto_read_text_in_voice,
			   read_vc_members_only = excluded.read_vc_members_only,
			   allow_member_dict = excluded.allow_member_dict,
			   updated_at = excluded.updated_at;`,
			st.GuildID, st.DefaultProvider, st.DefaultVoiceID, boolToInt(st.AutoAssignOpenJTalk),
			st.StyleID, st.SpeedScale, st.VolumePercent, st.MaxChars, boolToInt(st.AutoReadTextInVoice),
			boolToInt(st.ReadVCMembersOnly), boolToInt(st.AllowMemberDict), now.Unix(),
		)
		return err
	})
}

// GetTTSUserPref loads an exact (guildID, userID) preference (guildID == "" for global).
func (s *Store) GetTTSUserPref(ctx context.Context, guildID, userID string) (*TTSUserPref, error) {
	row := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at
		 FROM tts_user_prefs
		 WHERE guild_id = ? AND user_id = ?;`,
		guildID, userID,
	)
	pref, err := scanTTSUserPref(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get tts user pref: %w", err)
	}
	return &pref, nil
}

// ResolveTTSUserPref resolves a user's voice preference in priority order:
// manual guild override > manual global pref > auto-assigned guild pref.
func (s *Store) ResolveTTSUserPref(ctx context.Context, guildID, userID string) (*TTSUserPref, error) {
	if guildID == "" {
		return s.GetTTSUserPref(ctx, "", userID)
	}
	row := s.bots.reader.QueryRowContext(ctx,
		`SELECT guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at
		 FROM tts_user_prefs
		 WHERE user_id = ? AND guild_id IN (?, '')
		 ORDER BY is_auto ASC, (guild_id = ?) DESC
		 LIMIT 1;`,
		userID, guildID, guildID,
	)
	pref, err := scanTTSUserPref(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resolve tts user pref: %w", err)
	}
	return &pref, nil
}

// UpsertTTSUserPref creates or updates a user voice preference.
func (s *Store) UpsertTTSUserPref(ctx context.Context, pref TTSUserPref) error {
	now := pref.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	args := userPrefWriteArgs(pref, now)
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_user_prefs
			   (guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id, user_id) DO UPDATE SET
			   provider = excluded.provider,
			   voice_id = excluded.voice_id,
			   style_id = excluded.style_id,
			   speed_scale = excluded.speed_scale,
			   pitch_scale = excluded.pitch_scale,
			   alpha_scale = excluded.alpha_scale,
			   is_auto = excluded.is_auto,
			   updated_at = excluded.updated_at;`,
			args...,
		)
		return err
	})
}

// InsertTTSUserPrefIfAbsent atomically inserts pref only when (guild_id, user_id) does not exist.
// Returns true if a new row was inserted.
func (s *Store) InsertTTSUserPrefIfAbsent(ctx context.Context, pref TTSUserPref) (bool, error) {
	now := pref.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	args := userPrefWriteArgs(pref, now)
	var inserted bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		var err error
		inserted, err = execDeleteBool(ctx, tx,
			`INSERT OR IGNORE INTO tts_user_prefs
			   (guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			args...,
		)
		return err
	})
	return inserted, err
}

// ListGuildUserPrefs returns all guild-scoped user voice preferences for guildID.
func (s *Store) ListGuildUserPrefs(ctx context.Context, guildID string) ([]TTSUserPref, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT guild_id, user_id, provider, voice_id, style_id, speed_scale, pitch_scale, alpha_scale, is_auto, updated_at
		 FROM tts_user_prefs
		 WHERE guild_id = ?;`,
		guildID,
	)
	if err != nil {
		return nil, fmt.Errorf("list guild user prefs: %w", err)
	}
	return collectRows(rows, scanTTSUserPrefRow)
}

// DeleteTTSUserPref deletes an exact (guildID, userID) preference.
func (s *Store) DeleteTTSUserPref(ctx context.Context, guildID, userID string) (bool, error) {
	var deleted bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		var err error
		deleted, err = execDeleteBool(ctx, tx,
			`DELETE FROM tts_user_prefs WHERE guild_id = ? AND user_id = ?;`,
			guildID, userID,
		)
		return err
	})
	return deleted, err
}

// DeleteAllTTSUserPrefs deletes both guild override (guildID, userID) and global ("", userID) preferences.
func (s *Store) DeleteAllTTSUserPrefs(ctx context.Context, guildID, userID string) (int64, error) {
	var deleted int64
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM tts_user_prefs WHERE user_id = ? AND (guild_id = ? OR guild_id = '');`,
			userID, guildID,
		)
		if err != nil {
			return err
		}
		deleted, err = res.RowsAffected()
		return err
	})
	return deleted, err
}

// ListTTSDictEntries returns dictionary rules for guildID ordered by priority DESC, entry_id ASC.
func (s *Store) ListTTSDictEntries(ctx context.Context, guildID string) ([]TTSDictEntry, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT guild_id, entry_id, pattern, is_regex, replacement, priority, created_by, updated_at
		 FROM tts_dict_entries
		 WHERE guild_id = ?
		 ORDER BY priority DESC, entry_id ASC;`,
		guildID,
	)
	if err != nil {
		return nil, fmt.Errorf("list tts dict entries: %w", err)
	}
	return collectRows(rows, func(r *sql.Rows) (TTSDictEntry, error) {
		var e TTSDictEntry
		var isRegex int
		var updatedAt int64
		if err := r.Scan(&e.GuildID, &e.EntryID, &e.Pattern, &isRegex, &e.Replacement, &e.Priority, &e.CreatedBy, &updatedAt); err != nil {
			return TTSDictEntry{}, fmt.Errorf("scan tts dict entry: %w", err)
		}
		e.IsRegex = isRegex != 0
		e.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		return e, nil
	})
}

// CountTTSDictEntries returns the number of dictionary rules registered for guildID.
func (s *Store) CountTTSDictEntries(ctx context.Context, guildID string) (int, error) {
	var count int
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tts_dict_entries WHERE guild_id = ?;`,
		guildID,
	).Scan(&count)
	return count, err
}

// UpsertTTSDictEntry inserts or updates a guild dictionary rule and returns the persisted row including EntryID.
func (s *Store) UpsertTTSDictEntry(ctx context.Context, entry TTSDictEntry) (TTSDictEntry, error) {
	now := entry.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	isRegex := boolToInt(entry.IsRegex)
	saved := entry
	saved.UpdatedAt = now
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tts_dict_entries (guild_id, pattern, is_regex, replacement, priority, created_by, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(guild_id, pattern, is_regex) DO UPDATE SET
			   replacement = excluded.replacement,
			   priority = excluded.priority,
			   created_by = excluded.created_by,
			   updated_at = excluded.updated_at;`,
			entry.GuildID, entry.Pattern, isRegex, entry.Replacement, entry.Priority, entry.CreatedBy, now.Unix(),
		); err != nil {
			return fmt.Errorf("upsert tts dict entry: %w", err)
		}
		return tx.QueryRowContext(ctx,
			`SELECT entry_id FROM tts_dict_entries WHERE guild_id = ? AND pattern = ? AND is_regex = ?;`,
			entry.GuildID, entry.Pattern, isRegex,
		).Scan(&saved.EntryID)
	})
	if err != nil {
		return TTSDictEntry{}, err
	}
	return saved, nil
}

// DeleteTTSDictEntry deletes a dictionary rule scoped to guildID.
func (s *Store) DeleteTTSDictEntry(ctx context.Context, guildID string, entryID int64) (bool, error) {
	var deleted bool
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		var err error
		deleted, err = execDeleteBool(ctx, tx,
			`DELETE FROM tts_dict_entries WHERE guild_id = ? AND entry_id = ?;`,
			guildID, entryID,
		)
		return err
	})
	return deleted, err
}

// ListSpeakerCatalog returns all cached VOICEVOX speaker styles ordered by style_id ASC.
func (s *Store) ListSpeakerCatalog(ctx context.Context) ([]SpeakerCatalogEntry, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT style_id, speaker_name, style_name, speaker_uuid, updated_at
		 FROM tts_speaker_catalog
		 ORDER BY style_id ASC;`,
	)
	if err != nil {
		return nil, fmt.Errorf("list speaker catalog: %w", err)
	}
	return collectRows(rows, func(r *sql.Rows) (SpeakerCatalogEntry, error) {
		var e SpeakerCatalogEntry
		var updatedAt int64
		if err := r.Scan(&e.StyleID, &e.SpeakerName, &e.StyleName, &e.SpeakerUUID, &updatedAt); err != nil {
			return SpeakerCatalogEntry{}, fmt.Errorf("scan speaker catalog: %w", err)
		}
		e.UpdatedAt = time.Unix(updatedAt, 0).UTC()
		return e, nil
	})
}

func replaceSpeakerCatalogTx(ctx context.Context, tx *sql.Tx, entries []SpeakerCatalogEntry, ts int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM tts_speaker_catalog;`); err != nil {
		return fmt.Errorf("clear speaker catalog: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO tts_speaker_catalog (style_id, speaker_name, style_name, speaker_uuid, updated_at)
		 VALUES (?, ?, ?, ?, ?);`,
	)
	if err != nil {
		return fmt.Errorf("prepare speaker catalog insert: %w", err)
	}
	defer stmt.Close()
	for _, e := range entries {
		if _, err := stmt.ExecContext(ctx, e.StyleID, e.SpeakerName, e.StyleName, e.SpeakerUUID, ts); err != nil {
			return fmt.Errorf("insert speaker style %d: %w", e.StyleID, err)
		}
	}
	return nil
}

// ReplaceSpeakerCatalog atomically replaces the persisted VOICEVOX speaker catalog snapshot.
func (s *Store) ReplaceSpeakerCatalog(ctx context.Context, entries []SpeakerCatalogEntry, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.Unix()
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		return replaceSpeakerCatalogTx(ctx, tx, entries, ts)
	})
}

// SaveTTSActiveSessions atomically replaces persisted active VC sessions on graceful shutdown.
func (s *Store) SaveTTSActiveSessions(ctx context.Context, sessions []TTSActiveSession) error {
	nowUnix := time.Now().UTC().Unix()
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tts_active_sessions;`); err != nil {
			return fmt.Errorf("clear tts_active_sessions: %w", err)
		}
		if len(sessions) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO tts_active_sessions (guild_id, voice_channel_id, text_channel_id, saved_at)
			 VALUES (?, ?, ?, ?);`,
		)
		if err != nil {
			return fmt.Errorf("prepare tts_active_sessions insert: %w", err)
		}
		defer stmt.Close()
		for _, sess := range sessions {
			ts := nowUnix
			if !sess.SavedAt.IsZero() {
				ts = sess.SavedAt.UTC().Unix()
			}
			if _, err := stmt.ExecContext(ctx, sess.GuildID, sess.VoiceChannelID, sess.TextChannelID, ts); err != nil {
				return fmt.Errorf("insert active session %s: %w", sess.GuildID, err)
			}
		}
		return nil
	})
}

// DeleteTTSActiveSession deletes any persisted active VC session for guildID.
func (s *Store) DeleteTTSActiveSession(ctx context.Context, guildID string) error {
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM tts_active_sessions WHERE guild_id = ?;`, guildID)
		return err
	})
}

// PopTTSActiveSession atomically deletes and returns the saved active VC session for guildID.
func (s *Store) PopTTSActiveSession(ctx context.Context, guildID string) (*TTSActiveSession, error) {
	var sess TTSActiveSession
	var savedAt int64
	err := withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`DELETE FROM tts_active_sessions
			 WHERE guild_id = ?
			 RETURNING guild_id, voice_channel_id, text_channel_id, saved_at;`,
			guildID,
		).Scan(&sess.GuildID, &sess.VoiceChannelID, &sess.TextChannelID, &savedAt)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pop tts active session: %w", err)
	}
	sess.SavedAt = time.Unix(savedAt, 0).UTC()
	return &sess, nil
}

// ListTTSActiveSessions returns all currently persisted active VC sessions.
func (s *Store) ListTTSActiveSessions(ctx context.Context) ([]TTSActiveSession, error) {
	rows, err := s.bots.reader.QueryContext(ctx,
		`SELECT guild_id, voice_channel_id, text_channel_id, saved_at
		 FROM tts_active_sessions
		 ORDER BY guild_id ASC;`,
	)
	if err != nil {
		return nil, fmt.Errorf("list tts active sessions: %w", err)
	}
	return collectRows(rows, func(r *sql.Rows) (TTSActiveSession, error) {
		var sess TTSActiveSession
		var savedAt int64
		if err := r.Scan(&sess.GuildID, &sess.VoiceChannelID, &sess.TextChannelID, &savedAt); err != nil {
			return TTSActiveSession{}, fmt.Errorf("scan tts active session: %w", err)
		}
		sess.SavedAt = time.Unix(savedAt, 0).UTC()
		return sess, nil
	})
}

// GetTTSCatalogMeta loads the last synced embedded voicevox-go catalog metadata.
func (s *Store) GetTTSCatalogMeta(ctx context.Context) (*TTSCatalogMeta, error) {
	var meta TTSCatalogMeta
	var syncedAt int64
	err := s.bots.reader.QueryRowContext(ctx,
		`SELECT vvm_tier, bin_fingerprint, synced_at
		 FROM tts_catalog_meta
		 WHERE id = 1;`,
	).Scan(&meta.VVMTier, &meta.BinFingerprint, &syncedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get tts catalog meta: %w", err)
	}
	meta.SyncedAt = time.Unix(syncedAt, 0).UTC()
	return &meta, nil
}

// UpsertTTSCatalogMeta writes the embedded voicevox-go catalog metadata singleton row.
func (s *Store) UpsertTTSCatalogMeta(ctx context.Context, meta TTSCatalogMeta) error {
	now := meta.SyncedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO tts_catalog_meta (id, vvm_tier, bin_fingerprint, synced_at)
			 VALUES (1, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET
			   vvm_tier = excluded.vvm_tier,
			   bin_fingerprint = excluded.bin_fingerprint,
			   synced_at = excluded.synced_at;`,
			meta.VVMTier, meta.BinFingerprint, now.Unix(),
		)
		return err
	})
}

// ReplaceSpeakerCatalogWithMeta atomically replaces tts_speaker_catalog and updates tts_catalog_meta.
func (s *Store) ReplaceSpeakerCatalogWithMeta(ctx context.Context, entries []SpeakerCatalogEntry, meta TTSCatalogMeta) error {
	now := meta.SyncedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := now.Unix()
	return withImmediateTx(ctx, s.bots.writer, func(tx *sql.Tx) error {
		if err := replaceSpeakerCatalogTx(ctx, tx, entries, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO tts_catalog_meta (id, vvm_tier, bin_fingerprint, synced_at)
			 VALUES (1, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET
			   vvm_tier = excluded.vvm_tier,
			   bin_fingerprint = excluded.bin_fingerprint,
			   synced_at = excluded.synced_at;`,
			meta.VVMTier, meta.BinFingerprint, ts,
		); err != nil {
			return fmt.Errorf("upsert tts catalog meta: %w", err)
		}
		return nil
	})
}
