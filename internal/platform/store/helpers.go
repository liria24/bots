package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func collectRows[T any](rows *sql.Rows, scan func(*sql.Rows) (T, error)) ([]T, error) {
	defer rows.Close()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func execDeleteBool(ctx context.Context, execer sqlExecer, query string, args ...any) (bool, error) {
	res, err := execer.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func execBatchIN(
	ctx context.Context,
	tx *sql.Tx,
	prefix, suffix string,
	fixedPrefixArgs []any,
	keys []string,
	batchSize int,
) error {
	if len(keys) == 0 {
		return nil
	}
	if batchSize <= 0 {
		batchSize = evictDeleteBatchSize
	}
	for i := 0; i < len(keys); i += batchSize {
		end := min(i+batchSize, len(keys))
		batch := keys[i:end]
		placeholders := strings.Repeat("?,", len(batch))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, len(fixedPrefixArgs)+len(batch))
		args = append(args, fixedPrefixArgs...)
		for _, k := range batch {
			args = append(args, k)
		}
		if _, err := tx.ExecContext(ctx, prefix+placeholders+suffix, args...); err != nil {
			return fmt.Errorf("exec batch IN: %w", err)
		}
	}
	return nil
}

func scanTTSUserPref(scanner interface{ Scan(dest ...any) error }) (TTSUserPref, error) {
	var pref TTSUserPref
	var alpha sql.NullFloat64
	var isAuto int
	var updatedAt int64
	if err := scanner.Scan(
		&pref.GuildID, &pref.UserID, &pref.Provider, &pref.VoiceID, &pref.StyleID,
		&pref.SpeedScale, &pref.PitchScale, &alpha, &isAuto, &updatedAt,
	); err != nil {
		return TTSUserPref{}, err
	}
	if alpha.Valid {
		v := alpha.Float64
		pref.AlphaScale = &v
	}
	pref.IsAuto = isAuto != 0
	pref.UpdatedAt = time.Unix(updatedAt, 0).UTC()
	return pref, nil
}

func scanTTSUserPrefRow(rows *sql.Rows) (TTSUserPref, error) {
	pref, err := scanTTSUserPref(rows)
	if err != nil {
		return TTSUserPref{}, fmt.Errorf("scan guild user pref: %w", err)
	}
	return pref, nil
}

func userPrefWriteArgs(pref TTSUserPref, now time.Time) []any {
	var alpha sql.NullFloat64
	if pref.AlphaScale != nil {
		alpha = sql.NullFloat64{Float64: *pref.AlphaScale, Valid: true}
	}
	return []any{
		pref.GuildID, pref.UserID, pref.Provider, pref.VoiceID, pref.StyleID,
		pref.SpeedScale, pref.PitchScale, alpha, boolToInt(pref.IsAuto), now.Unix(),
	}
}
