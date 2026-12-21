package store

import (
	"context"
	"database/sql"
	"time"
)

// TTSTelemetryRollupRow represents an aggregated hourly telemetry window per TTS provider.
type TTSTelemetryRollupRow struct {
	WindowStart       int64   `json:"window_start"`
	WindowSeconds     int64   `json:"window_seconds"`
	Provider          string  `json:"provider"`
	Requests          int64   `json:"requests"`
	CacheHits         int64   `json:"cache_hits"`
	Errors            int64   `json:"errors"`
	SynthMsSum        int64   `json:"synth_ms_sum"`
	AudioMsSum        int64   `json:"audio_ms_sum"`
	LoadMsSum         int64   `json:"load_ms_sum"`
	VVMLoads          int64   `json:"vvm_loads"`
	VVMEvictions      int64   `json:"vvm_evictions"`
	P50Ms             int64   `json:"p50_ms"`
	P95Ms             int64   `json:"p95_ms"`
	PeakActiveVCs     int64   `json:"peak_active_vcs"`
	PeakParentRSSMB   float64 `json:"peak_parent_rss_mb"`
	PeakVoicevoxRSSMB float64 `json:"peak_voicevox_rss_mb"`
	PeakOJTRSSMB      float64 `json:"peak_ojt_rss_mb"`
}

// InsertTTSTelemetryRollup upserts aggregated telemetry rows, accumulating counters if a process
// restarts and flushes again within the same window_start bucket.
func (s *Store) InsertTTSTelemetryRollup(ctx context.Context, rows []TTSTelemetryRollupRow) error {
	if len(rows) == 0 {
		return nil
	}
	return withImmediateTx(ctx, s.BotsWriter(), func(tx *sql.Tx) error {
		const stmt = `INSERT INTO tts_telemetry_rollup (
			window_start, window_seconds, provider, requests, cache_hits, errors,
			synth_ms_sum, audio_ms_sum, load_ms_sum, vvm_loads, vvm_evictions,
			p50_ms, p95_ms, peak_active_vcs, peak_parent_rss_mb, peak_voicevox_rss_mb, peak_ojt_rss_mb
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(window_start, provider) DO UPDATE SET
			window_seconds = MAX(tts_telemetry_rollup.window_seconds, excluded.window_seconds),
			requests = tts_telemetry_rollup.requests + excluded.requests,
			cache_hits = tts_telemetry_rollup.cache_hits + excluded.cache_hits,
			errors = tts_telemetry_rollup.errors + excluded.errors,
			synth_ms_sum = tts_telemetry_rollup.synth_ms_sum + excluded.synth_ms_sum,
			audio_ms_sum = tts_telemetry_rollup.audio_ms_sum + excluded.audio_ms_sum,
			load_ms_sum = tts_telemetry_rollup.load_ms_sum + excluded.load_ms_sum,
			vvm_loads = tts_telemetry_rollup.vvm_loads + excluded.vvm_loads,
			vvm_evictions = tts_telemetry_rollup.vvm_evictions + excluded.vvm_evictions,
			p50_ms = MAX(tts_telemetry_rollup.p50_ms, excluded.p50_ms),
			p95_ms = MAX(tts_telemetry_rollup.p95_ms, excluded.p95_ms),
			peak_active_vcs = MAX(tts_telemetry_rollup.peak_active_vcs, excluded.peak_active_vcs),
			peak_parent_rss_mb = MAX(tts_telemetry_rollup.peak_parent_rss_mb, excluded.peak_parent_rss_mb),
			peak_voicevox_rss_mb = MAX(tts_telemetry_rollup.peak_voicevox_rss_mb, excluded.peak_voicevox_rss_mb),
			peak_ojt_rss_mb = MAX(tts_telemetry_rollup.peak_ojt_rss_mb, excluded.peak_ojt_rss_mb);`
		for _, r := range rows {
			if _, err := tx.ExecContext(ctx, stmt,
				r.WindowStart, r.WindowSeconds, r.Provider, r.Requests, r.CacheHits, r.Errors,
				r.SynthMsSum, r.AudioMsSum, r.LoadMsSum, r.VVMLoads, r.VVMEvictions,
				r.P50Ms, r.P95Ms, r.PeakActiveVCs, r.PeakParentRSSMB, r.PeakVoicevoxRSSMB, r.PeakOJTRSSMB,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// QueryTTSTelemetryRollup returns all telemetry rollup rows with window_start >= since.Unix().
func (s *Store) QueryTTSTelemetryRollup(ctx context.Context, since time.Time) ([]TTSTelemetryRollupRow, error) {
	rows, err := s.BotsReader().QueryContext(ctx, `SELECT
		window_start, window_seconds, provider, requests, cache_hits, errors,
		synth_ms_sum, audio_ms_sum, load_ms_sum, vvm_loads, vvm_evictions,
		p50_ms, p95_ms, peak_active_vcs, peak_parent_rss_mb, peak_voicevox_rss_mb, peak_ojt_rss_mb
		FROM tts_telemetry_rollup
		WHERE window_start >= ?
		ORDER BY window_start ASC, provider ASC;`, since.UTC().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TTSTelemetryRollupRow
	for rows.Next() {
		var r TTSTelemetryRollupRow
		if err := rows.Scan(
			&r.WindowStart, &r.WindowSeconds, &r.Provider, &r.Requests, &r.CacheHits, &r.Errors,
			&r.SynthMsSum, &r.AudioMsSum, &r.LoadMsSum, &r.VVMLoads, &r.VVMEvictions,
			&r.P50Ms, &r.P95Ms, &r.PeakActiveVCs, &r.PeakParentRSSMB, &r.PeakVoicevoxRSSMB, &r.PeakOJTRSSMB,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneTTSTelemetryRollup deletes telemetry rollup rows older than cutoff.
func (s *Store) PruneTTSTelemetryRollup(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.BotsWriter().ExecContext(ctx, `DELETE FROM tts_telemetry_rollup WHERE window_start < ?;`, cutoff.UTC().Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
