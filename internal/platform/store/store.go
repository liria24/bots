package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	sqlite "modernc.org/sqlite"
)

func init() {
	// Enable Linux OFD file locks before opening any SQLite connection so reader/writer pools
	// in the same process never strip each other's POSIX fcntl record locks on descriptor close.
	_, _ = sqlite.OFDLocking(true)
}

type dbPair struct {
	writer *sql.DB
	reader *sql.DB
	path   string
}

type pendingCacheTouch struct {
	hits         int
	lastAccessed time.Time
}

const (
	botsCacheSizeKB        = -1000 // ~1 MiB per conn
	botsReaderMaxConns     = 4
	ttsCacheSizeKB         = -1000 // ~1 MiB per conn
	ttsCacheReaderMaxConns = 4
)

// Store manages two separated SQLite databases (bots.db and tts_cache.db),
// each split into a single-connection immediate-locking writer pool and a
// bounded query_only reader pool (up to 4 concurrent readers, 2 idle).
type Store struct {
	dataDir  string
	bots     dbPair
	ttsCache dbPair

	flushMu       sync.Mutex
	touchMu       sync.Mutex
	pendingTouch  map[string]pendingCacheTouch
	lastTouchSync map[[16]byte]time.Time
	touchFlushCh  chan struct{}
	touchStopCh   chan struct{}
	touchDoneCh   chan struct{}

	cacheKeysMu        sync.RWMutex
	knownCacheKeys     map[[16]byte]uint16
	knownCacheEntries  int
	maxTTSCacheEntries int

	closeOnce sync.Once
	closeErr  error
}

// Open initializes bots.db and tts_cache.db inside dataDir and runs startup migrations.
func Open(ctx context.Context, dataDir string) (*Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("store: dataDir must not be empty")
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("store: resolve dataDir: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("store: mkdir %s: %w", absDir, err)
	}
	_ = os.Chmod(absDir, 0o700)

	botsPath := filepath.Join(absDir, "bots.db")
	ttsCachePath := filepath.Join(absDir, "tts_cache.db")

	botsPair, err := openPair(ctx, botsPath, migrateBotsDB, botsCacheSizeKB, botsReaderMaxConns)
	if err != nil {
		return nil, fmt.Errorf("store: open bots.db: %w", err)
	}

	ttsPair, err := openPair(ctx, ttsCachePath, migrateTTSCacheDB, ttsCacheSizeKB, ttsCacheReaderMaxConns)
	if err != nil {
		_ = closePair(ctx, &botsPair)
		return nil, fmt.Errorf("store: open tts_cache.db: %w", err)
	}

	s := &Store{
		dataDir:            absDir,
		bots:               botsPair,
		ttsCache:           ttsPair,
		pendingTouch:       make(map[string]pendingCacheTouch),
		lastTouchSync:      make(map[[16]byte]time.Time),
		touchFlushCh:       make(chan struct{}, 1),
		touchStopCh:        make(chan struct{}),
		touchDoneCh:        make(chan struct{}),
		knownCacheKeys:     make(map[[16]byte]uint16),
		maxTTSCacheEntries: MaxTTSCacheEntries,
	}
	if err := s.loadKnownCacheKeys(ctx); err != nil {
		_ = closePair(ctx, &ttsPair)
		_ = closePair(ctx, &botsPair)
		return nil, fmt.Errorf("store: load tts cache keys: %w", err)
	}
	go s.runTouchFlusher()
	return s, nil
}

func (s *Store) runTouchFlusher() {
	defer close(s.touchDoneCh)
	for {
		select {
		case <-s.touchStopCh:
			return
		case <-s.touchFlushCh:
			fCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = s.flushPendingCacheTouches(fCtx)
			cancel()
		}
	}
}

func openPair(ctx context.Context, dbPath string, migrateFn func(context.Context, *sql.DB) error, cacheSizeKB, readerMaxConns int) (dbPair, error) {
	writerDSN := buildSQLiteDSNWithCache(dbPath, true, cacheSizeKB)
	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return dbPair{}, fmt.Errorf("open writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	if err := writer.PingContext(ctx); err != nil {
		_ = writer.Close()
		return dbPair{}, fmt.Errorf("ping writer: %w", err)
	}
	if err := migrateFn(ctx, writer); err != nil {
		_ = writer.Close()
		return dbPair{}, fmt.Errorf("migrate: %w", err)
	}

	readerDSN := buildSQLiteDSNWithCache(dbPath, false, cacheSizeKB)
	reader, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = writer.Close()
		return dbPair{}, fmt.Errorf("open reader: %w", err)
	}
	reader.SetMaxOpenConns(readerMaxConns)
	reader.SetMaxIdleConns(min(readerMaxConns, 2))

	if err := reader.PingContext(ctx); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return dbPair{}, fmt.Errorf("ping reader: %w", err)
	}
	tightenSQLiteFilePerms(dbPath)

	return dbPair{
		writer: writer,
		reader: reader,
		path:   dbPath,
	}, nil
}

func tightenSQLiteFilePerms(dbPath string) {
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		_ = os.Chmod(p, 0o600)
	}
}

func buildSQLiteDSN(dbPath string, isWriter bool) string {
	return buildSQLiteDSNWithCache(dbPath, isWriter, botsCacheSizeKB)
}

func buildSQLiteDSNWithCache(dbPath string, isWriter bool, cacheSizeKB int) string {
	slash := filepath.ToSlash(dbPath)
	// Ensure Windows drive paths become valid SQLite file URIs (e.g. file:///E:/path/db).
	u := url.URL{
		Scheme: "file",
		Path:   "/" + strings.TrimPrefix(slash, "/"),
	}
	q := url.Values{}
	if isWriter {
		q.Add("_txlock", "immediate")
	}
	// Configure busy_timeout BEFORE journal_mode(WAL) so initial WAL transition respects the lock wait.
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "temp_store(MEMORY)")
	q.Add("_pragma", "journal_size_limit(16777216)")
	if cacheSizeKB != 0 {
		q.Add("_pragma", fmt.Sprintf("cache_size(%d)", cacheSizeKB))
	}
	if !isWriter {
		q.Add("_pragma", "query_only(ON)")
	}
	return u.String() + "?" + q.Encode()
}

// BotsReader returns the read-only pool for bots.db (intended for read queries/tests).
func (s *Store) BotsReader() *sql.DB {
	return s.bots.reader
}

// BotsWriter returns the single-connection writer pool for bots.db.
func (s *Store) BotsWriter() *sql.DB {
	return s.bots.writer
}

// TTSCacheReader returns the read-only pool for tts_cache.db.
func (s *Store) TTSCacheReader() *sql.DB {
	return s.ttsCache.reader
}

// TTSCacheWriter returns the single-connection writer pool for tts_cache.db.
func (s *Store) TTSCacheWriter() *sql.DB {
	return s.ttsCache.writer
}

// Close flushes pending audio cache hit metadata, closes reader pools,
// runs PRAGMA wal_checkpoint(TRUNCATE) on both writers, and closes writer pools.
func (s *Store) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		if s.touchStopCh != nil {
			close(s.touchStopCh)
			<-s.touchDoneCh
		}
		var errs []error
		if err := s.flushPendingCacheTouches(ctx); err != nil {
			errs = append(errs, fmt.Errorf("tts_cache.db flush touches: %w", err))
		}
		if err := closePair(ctx, &s.bots); err != nil {
			errs = append(errs, fmt.Errorf("bots.db: %w", err))
		}
		if err := closePair(ctx, &s.ttsCache); err != nil {
			errs = append(errs, fmt.Errorf("tts_cache.db: %w", err))
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

func closePair(ctx context.Context, pair *dbPair) error {
	var errs []error
	if pair.reader != nil {
		if err := pair.reader.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close reader: %w", err))
		}
	}
	if pair.writer != nil {
		if _, err := pair.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
			errs = append(errs, fmt.Errorf("wal_checkpoint: %w", err))
		}
		tightenSQLiteFilePerms(pair.path)
		if err := pair.writer.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close writer: %w", err))
		}
	}
	return errors.Join(errs...)
}

func withImmediateTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
