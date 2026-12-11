package sqlite

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

const timestampLayout = time.RFC3339Nano

// formatTimestamp renders a timestamp for storage or comparison. Every stored
// timestamp is normalized to UTC (trailing 'Z') so that lexicographic
// comparison, max() and DISTINCT over the TEXT columns agree with
// chronological order regardless of the location attached to the Go value.
// Mixed '+08:00'/'Z' representations of the same instant previously made
// archive-completeness counts and equality lookups silently wrong.
func formatTimestamp(t time.Time) string { return t.UTC().Format(timestampLayout) }

var shanghaiFixedZone = time.FixedZone("Asia/Shanghai", 8*60*60)

// shanghaiDayUTCBounds returns index-friendly lexicographic bounds for all
// RFC3339 / RFC3339Nano UTC ('Z') timestamps belonging to one Shanghai date.
// Using trailing '.' (ASCII 0x2E < 'Z' 0x5A) makes >= startBound and < endBound
// exact for both zero-nanosecond ("...T16:00:00Z") and sub-second
// ("...T16:00:00.123Z") representations on the primary-key B-tree.
func shanghaiDayUTCBounds(tradeDate string) (string, string, error) {
	day, err := time.ParseInLocation("2006-01-02", tradeDate, shanghaiFixedZone)
	if err != nil || day.Format("2006-01-02") != tradeDate {
		return "", "", fmt.Errorf("invalid trade date %q", tradeDate)
	}
	const boundLayout = "2006-01-02T15:04:05."
	return day.UTC().Format(boundLayout), day.AddDate(0, 0, 1).UTC().Format(boundLayout), nil
}

// bseStock reports whether a stock identity belongs to the Beijing Stock
// Exchange. BSE prints are out of the research universe in every stock
// dimension: the operator never trades them, and the upstream's BSE
// 5-minute series cannot satisfy the 48-slot completeness contract.
func bseStock(market int64, code string) bool {
	return market == 0 && strings.HasPrefix(code, "92")
}

// quoteAvailableRecords narrows a stock snapshot to the research universe:
// rows with a usable daily quote, excluding BSE prints.
func quoteAvailableRecords(records []graymarket.RankRecord) []graymarket.RankRecord {
	result := make([]graymarket.RankRecord, 0, len(records))
	for _, record := range records {
		if record.QuoteAvailable && !bseStock(record.Market, record.Code) {
			result = append(result, record)
		}
	}
	return result
}

// stockArchiveRecords keeps the non-BSE identities selected by the collector.
// A snapshot with at least one usable quote is strict mode, so unavailable rows
// are still rejected defensively. A snapshot with no usable quotes is the
// deliberate funds-only degradation path and keeps the full HS universe.
func stockArchiveRecords(records []graymarket.RankRecord) []graymarket.RankRecord {
	hasQuote := false
	for _, record := range records {
		if record.QuoteAvailable && !bseStock(record.Market, record.Code) {
			hasQuote = true
			break
		}
	}
	result := make([]graymarket.RankRecord, 0, len(records))
	for _, record := range records {
		if bseStock(record.Market, record.Code) || hasQuote && !record.QuoteAvailable {
			continue
		}
		result = append(result, record)
	}
	return result
}

type Store struct {
	db     *sql.DB
	reader *sql.DB
	cold   *sql.DB
	lease  *os.File
	// calendar feeds analytics; nil means date-derived features and labels
	// stay unavailable. Managed through WithAnalyticsCalendar.
	calendar *tradingcalendar.Calendar
}

func Open(path string) (*Store, error) {
	return OpenWithReadConns(path, 4)
}

func OpenWithReadConns(path string, readConns int) (*Store, error) {
	if _, err := os.Stat(path + ".restore-in-progress"); err == nil {
		return nil, fmt.Errorf("paired restore is incomplete; recover using the preserved safety copies before starting")
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("check restore marker: %w", err)
	}
	if readConns <= 0 {
		// Keep in sync with Open() and the SHADOWFLOW_SQLITE_READ_CONNS
		// default in config.Load: four concurrent WAL reader connections.
		readConns = 4
	}
	if readConns > 32 {
		readConns = 32
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	writerDSN := path
	var lease *os.File
	if path != ":memory:" {
		var err error
		lease, err = os.OpenFile(path+".service.lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open database service lease: %w", err)
		}
		if err := unix.Flock(int(lease.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
			_ = lease.Close()
			return nil, fmt.Errorf("database restore is in progress: %w", err)
		}
		// Recheck after acquiring the shared lease to close the race with a
		// restore that published its crash marker during startup.
		if _, err := os.Stat(path + ".restore-in-progress"); !os.IsNotExist(err) {
			_ = lease.Close()
			return nil, fmt.Errorf("paired restore marker is present or inaccessible")
		}
		writerDSN = sqliteDSN(path, "_pragma=busy_timeout(30000)", "_pragma=foreign_keys(ON)",
			"_pragma=synchronous(NORMAL)", "_pragma=journal_mode(WAL)", "_txlock=immediate")
	}
	db, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		if lease != nil {
			_ = lease.Close()
		}
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	store := &Store{db: db, lease: lease}
	success := false
	defer func() {
		if !success {
			_ = store.Close()
		}
	}()
	if err := configureSQLite(db, path); err != nil {
		return nil, fmt.Errorf("configure sqlite: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	if _, err := db.Exec(stockKlineQualitySchema); err != nil {
		return nil, fmt.Errorf("migrate kline quality: %w", err)
	}
	if _, err := db.Exec(relationCheckpointSchema); err != nil {
		return nil, fmt.Errorf("migrate relation checkpoints: %w", err)
	}
	if path != ":memory:" {
		// The schema exec forces sqlite to create the file; the database stores
		// the THS login session, so keep it private.
		if chmodErr := os.Chmod(path, 0o600); chmodErr != nil {
			return nil, fmt.Errorf("restrict database file permissions: %w", chmodErr)
		}
	}
	if _, err := db.Exec(limitUpSchema); err != nil {
		return nil, fmt.Errorf("migrate limit-up event tables: %w", err)
	}
	if _, err := db.Exec(thsFocusSchema); err != nil {
		return nil, fmt.Errorf("migrate THS focus tables: %w", err)
	}
	if err := dropLegacyThsThemeStock(store); err != nil {
		return nil, fmt.Errorf("drop legacy THS theme-stock index: %w", err)
	}
	if err := migrateThsThemeTabs(store); err != nil {
		return nil, fmt.Errorf("migrate THS limit-up chart tabs: %w", err)
	}
	if _, err := db.Exec(thsAuthSchema); err != nil {
		return nil, fmt.Errorf("migrate THS auth tables: %w", err)
	}
	if err := migrateRunLeases(db); err != nil {
		return nil, fmt.Errorf("migrate collection run leases: %w", err)
	}
	if path == ":memory:" {
		store.reader = db
	} else {
		reader, readerErr := sql.Open("sqlite", sqliteDSN(path, "_pragma=busy_timeout(5000)", "_pragma=foreign_keys(ON)", "_pragma=query_only(ON)"))
		if readerErr != nil {
			return nil, fmt.Errorf("open sqlite reader: %w", readerErr)
		}
		reader.SetMaxOpenConns(readConns)
		reader.SetMaxIdleConns(readConns)
		store.reader = reader
	}
	if err := migrateDailyQuoteColumns(db); err != nil {
		return nil, fmt.Errorf("migrate daily quote columns: %w", err)
	}
	if err := migrateStockArchiveQuality(db); err != nil {
		return nil, fmt.Errorf("migrate stock archive quality: %w", err)
	}
	if err := migrateStockResearchUniverse(store); err != nil {
		return nil, fmt.Errorf("migrate stock research universe: %w", err)
	}
	if err := migrateStockUniverseHS(store); err != nil {
		return nil, fmt.Errorf("migrate stock universe to HS: %w", err)
	}
	if err := migrateTHSVolumeLots(store); err != nil {
		return nil, fmt.Errorf("normalize THS kline volume units: %w", err)
	}
	if err := migrateResearchCloseModel(db); err != nil {
		return nil, fmt.Errorf("migrate 15:00 close snapshots: %w", err)
	}
	if err := migrateTimestampNormalization(db); err != nil {
		return nil, fmt.Errorf("normalize stored timestamps: %w", err)
	}
	if err := migrateLegacyBoardMoney(store); err != nil {
		return nil, fmt.Errorf("migrate legacy board money: %w", err)
	}
	if err := migrateBoardMoneyAvailability(store); err != nil {
		return nil, fmt.Errorf("migrate board money availability: %w", err)
	}
	if err := migrateQualityMissingSlices(db); err != nil {
		return nil, fmt.Errorf("normalize quality missing slices: %w", err)
	}
	if err := migrateArchivePlaceholders(store); err != nil {
		return nil, fmt.Errorf("migrate archive placeholders: %w", err)
	}
	if err := migrateArchiveMetadata(db); err != nil {
		return nil, fmt.Errorf("migrate archive metadata: %w", err)
	}
	if err := migrateArchiveRevisions(store); err != nil {
		return nil, fmt.Errorf("migrate archive revisions: %w", err)
	}
	if err := migrateLightweightArchiveStorage(store); err != nil {
		return nil, fmt.Errorf("migrate lightweight archive storage: %w", err)
	}
	if err := migrateRevisionMetadata(store); err != nil {
		return nil, fmt.Errorf("migrate revision metadata: %w", err)
	}
	if err := migrateAnalytics(store); err != nil {
		return nil, fmt.Errorf("migrate analytics: %w", err)
	}
	if err := migrateAnalyticsCalendarWindow(store); err != nil {
		return nil, fmt.Errorf("migrate analytics calendar window: %w", err)
	}
	if err := migrateAnalyticsLabelSemantics(store); err != nil {
		return nil, fmt.Errorf("migrate analytics label semantics: %w", err)
	}
	if err := recordSchemaMigration(store); err != nil {
		return nil, fmt.Errorf("record schema migration: %w", err)
	}
	if err := recoverExpiredRuns(context.Background(), db, time.Now()); err != nil {
		return nil, err
	}
	if err := cleanupMoneyStages(context.Background(), db); err != nil {
		return nil, fmt.Errorf("cleanup abandoned money stages: %w", err)
	}
	// Only expired leases were failed above; another process may still be
	// collecting against the same database, so retain all other live stages.
	if _, err := db.Exec(`DELETE FROM stock_board_relation_stage
WHERE run_id NOT IN (SELECT run_id FROM relation_sync_run WHERE status='running')`); err != nil {
		return nil, fmt.Errorf("cleanup orphaned relation stage: %w", err)
	}
	success = true
	return store, nil
}

// OpenWithCold keeps historical work in a separate, read-only connection pool.
// A configured but missing cold file is an error, not an empty new database.
func OpenWithCold(path, coldPath string, readConns int) (*Store, error) {
	store, err := OpenWithReadConns(path, readConns)
	if err != nil {
		return nil, err
	}
	if coldPath != "" {
		if err := store.openCold(path, coldPath, readConns); err != nil {
			_ = store.Close()
			return nil, err
		}
	}
	return store, nil
}

func (s *Store) openCold(mainPath, coldPath string, readConns int) error {
	info, err := os.Stat(coldPath)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("cold database must be an existing regular file: %s", coldPath)
	}
	if mainInfo, err := os.Stat(mainPath); err == nil && os.SameFile(mainInfo, info) {
		return fmt.Errorf("main and cold databases must be different files")
	}
	cold, err := sql.Open("sqlite", sqliteDSN(coldPath, "mode=ro", "_pragma=busy_timeout(5000)",
		"_pragma=query_only(ON)", "_pragma=cache_size(-8192)"))
	if err != nil {
		return fmt.Errorf("open cold database: %w", err)
	}
	coldConns := min(max(readConns, 1), 4)
	cold.SetMaxOpenConns(coldConns)
	cold.SetMaxIdleConns(coldConns)
	rows, err := cold.Query(`SELECT ` + recordColumns + ` FROM rank_intraday_work LIMIT 0`)
	if err != nil {
		_ = cold.Close()
		return fmt.Errorf("validate cold database columns: %w", err)
	}
	if err := rows.Close(); err != nil {
		_ = cold.Close()
		return err
	}
	s.cold = cold
	return nil
}

// configureSQLite applies connection-local pragmas explicitly. The schema also
// contains these pragmas for fresh databases, but existing databases and
// in-memory test databases must receive the same settings on every open.
func configureSQLite(db *sql.DB, path string) error {
	for _, statement := range []string{
		`PRAGMA busy_timeout=30000`,
		`PRAGMA synchronous=NORMAL`,
		`PRAGMA foreign_keys=ON`,
		// Cap the WAL file: bulk migrations and end-of-day batches push it to
		// a high-water mark of ~100MB+, and without a size limit a checkpoint
		// reuses but never shrinks it. Oversized WALs slow every reader and
		// writer that has to consult the wal-index.
		`PRAGMA journal_size_limit=67108864`,
	} {
		if _, err := db.Exec(statement); err != nil {
			return err
		}
	}
	if path != ":memory:" {
		if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
			return err
		}
	}
	return nil
}

// migrateLegacyBoardMoney folds the pre-board_money_5m board funding rows into
// the current table once. The old rank_snapshot research rows are then removed
// so there is one authoritative storage path for historical funding data.
func migrateLegacyBoardMoney(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='legacy_board_money_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO board_money_5m
(run_id,snapshot_at,trade_date,rank_type,rank,market,code,name,dark_money,regular_money,main_money_inflow,money_available,source_time,fetched_at)
SELECT run_id,snapshot_at,trade_date,rank_type,rank,market,code,name,dark_money,regular_money,main_money_inflow,
CASE WHEN money_available=1 OR dark_money<>0 OR regular_money<>0 OR main_money_inflow<>0 THEN 1 ELSE 0 END,
CAST(CASE WHEN quote_time GLOB '[0-9]*' THEN quote_time ELSE '0' END AS INTEGER),fetched_at
FROM rank_snapshot
WHERE snapshot_kind='research_5m' AND rank_type IN ('industry','concept')`); err != nil {
		return err
	}
	var legacyRows, migratedRows int
	if err := tx.QueryRow(`SELECT count(*) FROM rank_snapshot
WHERE snapshot_kind='research_5m' AND rank_type IN ('industry','concept')`).Scan(&legacyRows); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT count(*) FROM board_money_5m AS money
WHERE EXISTS (SELECT 1 FROM rank_snapshot AS legacy
WHERE legacy.snapshot_kind='research_5m' AND legacy.rank_type IN ('industry','concept')
AND legacy.trade_date=money.trade_date AND legacy.snapshot_at=money.snapshot_at
AND legacy.rank_type=money.rank_type AND legacy.market=money.market AND legacy.code=money.code)`).Scan(&migratedRows); err != nil {
		return err
	}
	if legacyRows != migratedRows {
		return fmt.Errorf("legacy board money migration incomplete: expected %d rows, migrated %d", legacyRows, migratedRows)
	}
	if _, err := tx.Exec(`DELETE FROM rank_snapshot
WHERE snapshot_kind='research_5m' AND rank_type IN ('industry','concept')`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM raw_response
WHERE snapshot_kind='research_5m' AND rank_type IN ('industry','concept')`); err != nil {
		return err
	}
	now := formatTimestamp(time.Now())
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at)
VALUES ('legacy_board_money_v1',?)`, now); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateBoardMoneyAvailability repairs historical rows written before the
// explicit availability bit was populated. The old API returned funding
// values even when the bit was left at its zero default; non-zero funding is
// therefore authoritative for those legacy rows.
func migrateBoardMoneyAvailability(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance WHERE name='board_money_available_v2')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE board_money_5m SET money_available=1
WHERE money_available=0 AND (dark_money<>0 OR regular_money<>0 OR main_money_inflow<>0)`); err != nil {
		return err
	}
	now := formatTimestamp(time.Now())
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at) VALUES ('board_money_available_v2',?)`, now); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateArchivePlaceholders removes rows that represented unavailable money
// rather than an observed point. Stock rows carrying a real five-minute K-line
// are retained because that table is the current join target for both series.
func migrateArchivePlaceholders(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance WHERE name='archive_placeholders_v2')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT trade_date FROM board_money_5m WHERE money_available=0
UNION SELECT trade_date FROM stock_research_5m WHERE money_available=0 AND kline_available=0`)
	if err != nil {
		return err
	}
	var affectedDates []string
	for rows.Next() {
		var tradeDate string
		if err := rows.Scan(&tradeDate); err != nil {
			rows.Close()
			return err
		}
		affectedDates = append(affectedDates, tradeDate)
	}
	// This migration deletes rows and records a permanent done marker; a
	// truncated date list must fail instead of completing partially.
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM board_money_5m WHERE money_available=0`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM stock_research_5m WHERE money_available=0 AND kline_available=0`); err != nil {
		return err
	}
	now := formatTimestamp(time.Now())
	if len(affectedDates) > 0 {
		// Recount only the dates whose placeholder rows were deleted; the
		// unbounded UPDATE ran two correlated subqueries per quality row over
		// the whole archive history.
		placeholders := strings.TrimRight(strings.Repeat("?,", len(affectedDates)), ",")
		args := make([]any, 0, len(affectedDates)+1)
		args = append(args, now)
		for _, date := range affectedDates {
			args = append(args, date)
		}
		if _, err := tx.Exec(`UPDATE stock_archive_quality SET
money_rows=(SELECT coalesce(sum(money_available),0) FROM stock_research_5m AS research WHERE research.trade_date=stock_archive_quality.trade_date),
kline_rows=(SELECT coalesce(sum(kline_available),0) FROM stock_research_5m AS research WHERE research.trade_date=stock_archive_quality.trade_date),
updated_at=? WHERE trade_date IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}
	for _, tradeDate := range affectedDates {
		if err := refreshArchiveManifest(context.Background(), tx, tradeDate); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at) VALUES ('archive_placeholders_v2',?)`, now); err != nil {
		return err
	}
	return tx.Commit()
}

func recordSchemaMigration(store *Store) error {
	started := time.Now()
	_, err := store.db.Exec(`INSERT INTO schema_migration(version,applied_at,duration_ms,checksum)
VALUES (1,?,?,?)
ON CONFLICT(version) DO UPDATE SET checksum=excluded.checksum`,
		formatTimestamp(time.Now()), time.Since(started).Milliseconds(), fmt.Sprintf("%x", sha256.Sum256([]byte(schema))))
	return err
}

func (s *Store) Close() error {
	var closeErr error
	if s.cold != nil {
		closeErr = s.cold.Close()
	}
	if s.reader != nil && s.reader != s.db {
		if err := s.reader.Close(); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if err := s.db.Close(); err != nil {
		closeErr = errors.Join(closeErr, err)
	}
	if s.lease != nil {
		closeErr = errors.Join(closeErr, s.lease.Close())
	}
	return closeErr
}

func migrateStockArchiveQuality(db *sql.DB) error {
	for _, statement := range []string{
		`ALTER TABLE rank_snapshot ADD COLUMN money_available INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE board_money_5m ADD COLUMN money_available INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE stock_research_5m ADD COLUMN money_available INTEGER NOT NULL DEFAULT 0`,
	} {
		if _, err := db.Exec(statement); err != nil && !strings.Contains(err.Error(), "duplicate column") && !strings.Contains(err.Error(), "no such table") {
			return err
		}
	}
	columns := map[string]bool{}
	rows, err := db.Query(`PRAGMA table_info(stock_archive_quality)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	// A truncated column scan would re-ADD an existing column and fail Open.
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, migration := range []struct{ name, definition string }{
		{"expected_kline_stocks", "INTEGER NOT NULL DEFAULT 0"},
		{"daily_kline_rows", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if !columns[migration.name] {
			if _, err := db.Exec(`ALTER TABLE stock_archive_quality ADD COLUMN ` + migration.name + ` ` + migration.definition); err != nil {
				return err
			}
		}
	}
	// Existing archives predate explicit daily-K accounting. Quote-available
	// close rows are the authoritative daily bars for those dates.
	_, err = db.Exec(`UPDATE stock_archive_quality SET
expected_kline_stocks=(SELECT count(*) FROM rank_snapshot WHERE trade_date=stock_archive_quality.trade_date
AND snapshot_kind='daily_close' AND rank_type='stock' AND quote_available=1),
daily_kline_rows=(SELECT count(*) FROM rank_snapshot WHERE trade_date=stock_archive_quality.trade_date
AND snapshot_kind='daily_close' AND rank_type='stock' AND quote_available=1)
WHERE expected_kline_stocks=0 AND daily_kline_rows=0`)
	return err
}

// migrateStockUniverseHS removes every BSE print (market 0, code 92xxxx)
// from all stock dimensions — identity snapshots, 5-minute money and kline
// rows, kline provenance — and recomputes the per-day quality and manifest
// accounting for the narrowed HS universe. The operator never trades BSE and
// the upstream's BSE 5-minute series cannot satisfy the 48-slot contract.
// Sealed revision rows keep their historical counts on purpose: they audit
// what was sealed at the time.
func migrateStockUniverseHS(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='stock_universe_hs_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Days whose 5-minute money was already degraded by the hot/cold
	// lifecycle (money rows pruned, manifest still sealed complete) must keep
	// their sealed manifests: refreshing them against the degraded tables
	// would flip sealed days to incomplete.
	degraded := map[string]bool{}
	moneyRows, err := tx.QueryContext(context.Background(), `SELECT trade_date FROM stock_archive_quality WHERE money_rows=0 AND kline_rows>0`)
	if err != nil {
		return err
	}
	for moneyRows.Next() {
		var tradeDate string
		if err := moneyRows.Scan(&tradeDate); err != nil {
			moneyRows.Close()
			return err
		}
		degraded[tradeDate] = true
	}
	moneyRows.Close()
	if err := moneyRows.Err(); err != nil {
		return err
	}
	for _, query := range []string{
		`DELETE FROM stock_research_5m WHERE market=0 AND code LIKE '92%'`,
		`DELETE FROM stock_kline_source WHERE market=0 AND code LIKE '92%'`,
		`DELETE FROM rank_snapshot WHERE rank_type='stock' AND market=0 AND code LIKE '92%'`,
	} {
		if _, err := tx.Exec(query); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE stock_archive_quality AS q SET
	expected_stocks=(SELECT count(*) FROM rank_snapshot WHERE trade_date=q.trade_date
		AND snapshot_kind='daily_close' AND rank_type='stock'),
	expected_kline_stocks=(SELECT count(*) FROM rank_snapshot WHERE trade_date=q.trade_date
		AND snapshot_kind='daily_close' AND rank_type='stock' AND quote_available=1),
	daily_close_rows=(SELECT count(*) FROM rank_snapshot WHERE trade_date=q.trade_date
		AND snapshot_kind='daily_close' AND rank_type='stock'),
	daily_kline_rows=(SELECT coalesce(sum(quote_available),0) FROM rank_snapshot WHERE trade_date=q.trade_date
		AND snapshot_kind='daily_close' AND rank_type='stock'),
	money_rows=(SELECT coalesce(sum(money_available),0) FROM stock_research_5m WHERE trade_date=q.trade_date),
	kline_rows=(SELECT coalesce(sum(kline_available),0) FROM stock_research_5m WHERE trade_date=q.trade_date),
	kline_archived_at=CASE
		WHEN (SELECT coalesce(sum(kline_available),0) FROM stock_research_5m WHERE trade_date=q.trade_date)
			= (SELECT count(*) FROM rank_snapshot WHERE trade_date=q.trade_date
				AND snapshot_kind='daily_close' AND rank_type='stock' AND quote_available=1) * q.expected_points
		THEN coalesce(q.kline_archived_at, q.updated_at) ELSE NULL END`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at) VALUES('stock_universe_hs_v1',?)`,
		formatTimestamp(time.Now().UTC())); err != nil {
		return err
	}
	dates, err := tx.QueryContext(context.Background(), `SELECT DISTINCT trade_date FROM stock_archive_quality ORDER BY trade_date`)
	if err != nil {
		return err
	}
	var tradeDates []string
	for dates.Next() {
		var tradeDate string
		if err := dates.Scan(&tradeDate); err != nil {
			dates.Close()
			return err
		}
		tradeDates = append(tradeDates, tradeDate)
	}
	dates.Close()
	if err := dates.Err(); err != nil {
		return err
	}
	for _, tradeDate := range tradeDates {
		if degraded[tradeDate] {
			continue
		}
		if err := refreshArchiveManifest(context.Background(), tx, tradeDate); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	slog.Info("stock universe narrowed to HS: BSE prints removed",
		"tables", "rank_snapshot,stock_research_5m,stock_kline_source")
	return nil
}

// migrateTHSVolumeLots rewrites THS-sourced five-minute rows from shares into
// lots. THS reports field 13 in shares while Eastmoney reports lots, so the
// first THS archive (2026-11-13) was stored 100x too large and its derived
// turnover rate was inflated by the same factor. Only rows whose provenance is
// THS are touched; Eastmoney rows and unknown legacy rows stay as-is. The
// marker makes the rewrite idempotent because rounding is not reversible.
func migrateTHSVolumeLots(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='ths_volume_lots_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Restrict the rewrite to the partitions that actually carry THS rows.
	// A correlated full-table UPDATE over years of archived minutes would
	// otherwise hold the write lock for minutes during startup.
	rows, err := tx.Query(`SELECT DISTINCT trade_date FROM stock_kline_source WHERE source=?`,
		graymarket.KlineSourceTHSFiveMinute)
	if err != nil {
		return err
	}
	var tradeDates []string
	for rows.Next() {
		var tradeDate string
		if err := rows.Scan(&tradeDate); err != nil {
			rows.Close()
			return err
		}
		tradeDates = append(tradeDates, tradeDate)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(tradeDates) > 0 {
		statement, err := tx.Prepare(`UPDATE stock_research_5m AS research SET
volume=(volume+50)/100,
turnover_rate_ppm=(research.turnover_rate_ppm+50)/100
WHERE research.trade_date=? AND research.kline_available=1
AND EXISTS(SELECT 1 FROM stock_kline_source source
	WHERE source.trade_date=research.trade_date AND source.market=research.market
	AND source.code=research.code AND source.source=? )`)
		if err != nil {
			return err
		}
		for _, tradeDate := range tradeDates {
			if _, err := statement.Exec(tradeDate, graymarket.KlineSourceTHSFiveMinute); err != nil {
				statement.Close()
				return err
			}
		}
		if err := statement.Close(); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at) VALUES('ths_volume_lots_v1',?)`,
		formatTimestamp(time.Now().UTC())); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateStockResearchUniverse removes placeholder five-minute rows for
// suspended or otherwise unavailable daily quotes. Daily identity snapshots
// remain in rank_snapshot; stock_research_5m contains only archive-eligible
// securities with a usable daily bar.
func migrateStockResearchUniverse(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='stock_research_universe_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT trade_date,market,code
FROM rank_snapshot WHERE snapshot_kind='daily_close' AND rank_type='stock'
AND quote_available=0 ORDER BY trade_date,market,code`)
	if err != nil {
		return err
	}
	type unavailableStock struct {
		tradeDate string
		market    int64
		code      string
	}
	var stocks []unavailableStock
	dates := make(map[string]struct{})
	for rows.Next() {
		var stock unavailableStock
		if err := rows.Scan(&stock.tradeDate, &stock.market, &stock.code); err != nil {
			rows.Close()
			return err
		}
		stocks = append(stocks, stock)
		dates[stock.tradeDate] = struct{}{}
	}
	// This migration writes a permanent done marker; a truncated stock list
	// must fail instead of completing partially.
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, stock := range stocks {
		if _, err := tx.Exec(`DELETE FROM stock_research_5m
WHERE trade_date=? AND market=? AND code=?`, stock.tradeDate, stock.market, stock.code); err != nil {
			return err
		}
	}
	now := formatTimestamp(time.Now())
	for date := range dates {
		var moneyRows, klineRows int
		if err := tx.QueryRow(`SELECT coalesce(sum(money_available),0),coalesce(sum(kline_available),0)
FROM stock_research_5m WHERE trade_date=?`, date).Scan(&moneyRows, &klineRows); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE stock_archive_quality SET money_rows=?,kline_rows=?,
money_archived_at=CASE WHEN ?>0 THEN coalesce(money_archived_at,?) ELSE NULL END,
kline_archived_at=CASE WHEN ?=expected_kline_stocks*expected_points THEN coalesce(kline_archived_at,?) ELSE NULL END,
updated_at=? WHERE trade_date=?`, moneyRows, klineRows, moneyRows, now, klineRows, now, now, date); err != nil {
			return err
		}
		if err := refreshArchiveManifest(context.Background(), tx, date); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at)
VALUES ('stock_research_universe_v1',?)`, now); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateDailyQuoteColumns(db *sql.DB) error {
	migrations := []struct{ name, definition string }{
		{"open_price", "REAL NOT NULL DEFAULT 0"},
		{"high_price", "REAL NOT NULL DEFAULT 0"},
		{"low_price", "REAL NOT NULL DEFAULT 0"},
		{"close_price", "REAL NOT NULL DEFAULT 0"},
		{"previous_close", "REAL NOT NULL DEFAULT 0"},
		{"change_value", "REAL NOT NULL DEFAULT 0"},
		{"volume", "INTEGER NOT NULL DEFAULT 0"},
		{"turnover", "INTEGER NOT NULL DEFAULT 0"},
		{"turnover_rate", "REAL NOT NULL DEFAULT 0"},
		{"amplitude", "REAL NOT NULL DEFAULT 0"},
		{"quote_available", "INTEGER NOT NULL DEFAULT 0"},
		{"money_available", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, table := range []string{"rank_intraday_work", "rank_snapshot"} {
		columns := map[string]bool{}
		rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var cid, notNull, primaryKey int
			var name, columnType string
			var defaultValue any
			if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
				rows.Close()
				return err
			}
			columns[name] = true
		}
		// A truncated column scan would re-ADD an existing column and fail Open.
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, migration := range migrations {
			if !columns[migration.name] {
				if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + migration.name + ` ` + migration.definition); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func migrateResearchCloseModel(db *sql.DB) error {
	columns := map[string]bool{}
	rows, err := db.Query(`PRAGMA table_info(research_quality)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	// A truncated column scan would re-ADD an existing column and fail Open.
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, migration := range []struct{ name, sql string }{
		{"expected_daily_close", `ALTER TABLE research_quality ADD COLUMN expected_daily_close INTEGER NOT NULL DEFAULT 1`},
		{"collected_daily_close", `ALTER TABLE research_quality ADD COLUMN collected_daily_close INTEGER NOT NULL DEFAULT 0`},
		{"missing_daily_close_json", `ALTER TABLE research_quality ADD COLUMN missing_daily_close_json TEXT NOT NULL DEFAULT '["15:00"]'`},
	} {
		if !columns[migration.name] {
			if _, err := db.Exec(migration.sql); err != nil {
				return err
			}
		}
	}

	// The column additions above must run on every open (fresh databases),
	// but the data move and per-day quality recompute below scan the largest
	// tables and grow linearly with archived history; run them exactly once.
	var migrated int
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='research_close_model_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT OR IGNORE INTO rank_snapshot (
run_id,snapshot_at,trade_date,requested_date,snapshot_kind,rank_type,rank,market,code,name,quote_time,
latest_price_raw,change_pct,money_available,dark_money,regular_money,main_money_inflow,dark_activity,dark_inflow_ratio,
up_count,flat_count,down_count,leader_name,leader_code,source_version,source_sort_flag,source_descending,fetched_at,created_at)
SELECT run_id,snapshot_at,trade_date,requested_date,'daily_close',rank_type,rank,market,code,name,quote_time,
latest_price_raw,change_pct,money_available,dark_money,regular_money,main_money_inflow,dark_activity,dark_inflow_ratio,
up_count,flat_count,down_count,leader_name,leader_code,source_version,source_sort_flag,source_descending,fetched_at,created_at
FROM rank_snapshot WHERE snapshot_kind='research_5m' AND rank_type IN ('industry','concept')
AND strftime('%H:%M', snapshot_at, '+8 hours')='15:00'`)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM rank_snapshot WHERE snapshot_kind='research_5m'
AND rank_type IN ('industry','concept') AND strftime('%H:%M', snapshot_at, '+8 hours')='15:00'`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO raw_response
(run_id,snapshot_at,snapshot_kind,rank_type,page,content_encoding,compression,body,fetched_at)
SELECT run_id,snapshot_at,'daily_close',rank_type,page,content_encoding,compression,body,fetched_at
FROM raw_response WHERE snapshot_kind='research_5m' AND rank_type IN ('industry','concept')
	AND strftime('%H:%M', snapshot_at, '+8 hours')='15:00'`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM raw_response WHERE snapshot_kind='research_5m'
	AND rank_type IN ('industry','concept') AND strftime('%H:%M', snapshot_at, '+8 hours')='15:00'`); err != nil {
		return err
	}

	qualityRows, err := tx.Query(`SELECT trade_date,rank_type FROM research_quality ORDER BY trade_date,rank_type`)
	if err != nil {
		return err
	}
	type qualityKey struct{ tradeDate, rankType string }
	var keys []qualityKey
	for qualityRows.Next() {
		var key qualityKey
		if err := qualityRows.Scan(&key.tradeDate, &key.rankType); err != nil {
			qualityRows.Close()
			return err
		}
		keys = append(keys, key)
	}
	if err := qualityRows.Err(); err != nil {
		qualityRows.Close()
		return err
	}
	if err := qualityRows.Close(); err != nil {
		return err
	}
	for _, key := range keys {
		researchMinutes, err := snapshotMinutes(context.Background(), tx, "board_money_5m", key.tradeDate, graymarket.RankType(key.rankType), "")
		if err != nil {
			return err
		}
		if len(researchMinutes) == 0 {
			researchMinutes, err = snapshotMinutes(context.Background(), tx, "rank_snapshot", key.tradeDate, graymarket.RankType(key.rankType), string(graymarket.SnapshotResearch5m))
			if err != nil {
				return err
			}
		}
		closeMinutes, err := snapshotMinutes(context.Background(), tx, "rank_snapshot", key.tradeDate, graymarket.RankType(key.rankType), string(graymarket.SnapshotDailyClose))
		if err != nil {
			return err
		}
		missingResearch, _ := json.Marshal(missing(expectedResearchTimes(), researchMinutes))
		missingClose, _ := json.Marshal(missing(expectedDailyCloseTimes(), closeMinutes))
		if _, err := tx.Exec(`UPDATE research_quality SET expected_research=48,collected_research=?,
expected_daily_close=1,collected_daily_close=?,missing_research_json=?,missing_daily_close_json=?
WHERE trade_date=? AND rank_type=?`, len(researchMinutes), len(filterDailyCloseMinutes(closeMinutes)),
			string(missingResearch), string(missingClose), key.tradeDate, key.rankType); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at) VALUES ('research_close_model_v1',?)
ON CONFLICT(name) DO UPDATE SET completed_at=excluded.completed_at`, formatTimestamp(time.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateTimestampNormalization rewrites offset-aware snapshot timestamps
// (historically written as '+08:00') to the UTC 'Z' form that every writer
// now produces via formatTimestamp. Mixed representations of the same
// instant break string equality, max(), BETWEEN and count(DISTINCT ...) on
// these TEXT columns — most damagingly the archive-completeness checks,
// which would see doubled rows and never report a day as complete. OR
// REPLACE resolves rows that already exist in both forms (e.g. a backfill
// wrote 'Z' while live collection wrote '+08:00'): the migrated
// live-collected row wins.
func migrateTimestampNormalization(db *sql.DB) error {
	var migrated int
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='timestamp_normalization_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{
		"rank_intraday_work", "rank_snapshot", "board_money_5m", "raw_response", "collection_run",
	} {
		if _, err := tx.Exec(`UPDATE OR REPLACE ` + table + `
SET snapshot_at=strftime('%Y-%m-%dT%H:%M:%SZ', snapshot_at)
WHERE snapshot_at LIKE '%+__:__'`); err != nil {
			return fmt.Errorf("normalize %s timestamps: %w", table, err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at) VALUES ('timestamp_normalization_v1',?)
ON CONFLICT(name) DO UPDATE SET completed_at=excluded.completed_at`, formatTimestamp(time.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SaveIntraday(ctx context.Context, runID string, snapshot graymarket.RankSnapshot, keepRaw bool) error {
	if snapshot.RankType != graymarket.RankIndustry && snapshot.RankType != graymarket.RankConcept {
		return fmt.Errorf("intraday snapshot cannot contain rank type %s", snapshot.RankType)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertRecords(ctx, tx, "rank_intraday_work", runID, "", "", snapshot.Records); err != nil {
		return err
	}
	if keepRaw {
		rawKind := graymarket.SnapshotResearch5m
		if snapshot.SnapshotAt.Format("15:04") == "15:00" {
			rawKind = graymarket.SnapshotDailyClose
		}
		for _, page := range snapshot.RawPages {
			if err := insertRawPage(ctx, tx, runID, snapshot.SnapshotAt, rawKind, snapshot.RankType, page); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) SaveDailyClose(ctx context.Context, runID string, snapshot graymarket.RankSnapshot) error {
	if snapshot.RankType != graymarket.RankStock && snapshot.RankType != graymarket.RankIndustry && snapshot.RankType != graymarket.RankConcept {
		return fmt.Errorf("daily close snapshot cannot contain rank type %s", snapshot.RankType)
	}
	if snapshot.SnapshotAt.Format("15:04") != "15:00" {
		return fmt.Errorf("daily close snapshot_at must be 15:00, got %s", snapshot.SnapshotAt.Format("15:04"))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	records := snapshot.Records
	if snapshot.RankType == graymarket.RankStock {
		records = quoteAvailableRecords(snapshot.Records)
		// A retry replaces the stock daily-close generation. Without this
		// delete, a shorter retry would leave stale identities that no longer
		// belong to the current money-curve request universe.
		if _, err := tx.ExecContext(ctx, `DELETE FROM rank_snapshot
WHERE trade_date=? AND snapshot_kind='daily_close' AND rank_type='stock'`, snapshot.TradeDate); err != nil {
			return err
		}
		if err := deleteRawResponseDay(ctx, tx, snapshot.TradeDate, graymarket.SnapshotDailyClose, graymarket.RankStock); err != nil {
			return err
		}
	}
	if len(records) == 0 {
		return fmt.Errorf("daily close snapshot has no eligible records for %s", snapshot.RankType)
	}
	if err := insertRecords(ctx, tx, "rank_snapshot", runID, snapshot.RequestedDate, string(graymarket.SnapshotDailyClose), records); err != nil {
		return err
	}
	for _, page := range snapshot.RawPages {
		if err := insertRawPage(ctx, tx, runID, snapshot.SnapshotAt, graymarket.SnapshotDailyClose, snapshot.RankType, page); err != nil {
			return err
		}
	}
	// A daily quote refresh changes the raw data behind any existing seal.
	// Invalidate that generation in the same transaction; readers can then
	// reject a stale seal without hashing every minute of the whole market.
	if _, err := tx.ExecContext(ctx, `UPDATE daily_archive_manifest SET updated_at=? WHERE trade_date=?`,
		formatTimestamp(time.Now()), snapshot.TradeDate); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SaveBoardArchive(ctx context.Context, runID string, snapshot graymarket.RankSnapshot, points []graymarket.MoneyPoint) error {
	if snapshot.RankType != graymarket.RankIndustry && snapshot.RankType != graymarket.RankConcept {
		return fmt.Errorf("board archive cannot contain rank type %s", snapshot.RankType)
	}
	if snapshot.SnapshotAt.Format("15:04") != "15:00" {
		return fmt.Errorf("board close snapshot_at must be 15:00, got %s", snapshot.SnapshotAt.Format("15:04"))
	}
	if len(snapshot.Records) == 0 {
		return fmt.Errorf("incomplete %s board archive: records=%d points=%d", snapshot.RankType, len(snapshot.Records), len(points))
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM board_money_5m WHERE trade_date=? AND rank_type=?`, snapshot.TradeDate, string(snapshot.RankType)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rank_snapshot WHERE trade_date=? AND snapshot_kind='daily_close' AND rank_type=?`, snapshot.TradeDate, string(snapshot.RankType)); err != nil {
		return err
	}
	if err := deleteRawResponseDay(ctx, tx, snapshot.TradeDate, graymarket.SnapshotDailyClose, snapshot.RankType); err != nil {
		return err
	}
	if err := insertRecords(ctx, tx, "rank_snapshot", runID, snapshot.TradeDate, string(graymarket.SnapshotDailyClose), snapshot.Records); err != nil {
		return err
	}
	for _, page := range snapshot.RawPages {
		if err := insertRawPage(ctx, tx, runID, snapshot.SnapshotAt, graymarket.SnapshotDailyClose, snapshot.RankType, page); err != nil {
			return err
		}
	}
	for _, point := range points {
		clock := point.SnapshotAt.Format("15:04")
		if point.TradeDate != snapshot.TradeDate || point.RankType != snapshot.RankType || !isResearchMinute(clock) && clock != "15:00" {
			return fmt.Errorf("invalid %s board money point %s %s", snapshot.RankType, point.Code, point.SnapshotAt)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO board_money_5m
(run_id,snapshot_at,trade_date,rank_type,rank,market,code,name,dark_money,regular_money,main_money_inflow,money_available,source_time,fetched_at)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, runID, formatTimestamp(point.SnapshotAt), point.TradeDate, string(point.RankType), point.Rank,
			point.Market, point.Code, point.Name, point.DarkMoney, point.RegularMoney, point.MainMoneyInflow, 1, point.SourceTime, formatTimestamp(point.FetchedAt))
		if err != nil {
			return err
		}
	}
	minutes, err := snapshotMinutes(ctx, tx, "rank_intraday_work", snapshot.TradeDate, snapshot.RankType, "")
	if err != nil {
		return err
	}
	researchMinutes, err := snapshotMinutes(ctx, tx, "board_money_5m", snapshot.TradeDate, snapshot.RankType, "")
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	summary := repository.QualitySummary{
		TradeDate: snapshot.TradeDate, RankType: snapshot.RankType,
		ExpectedMinutes: 240, CollectedMinutes: len(minutes),
		ExpectedResearch: 48, CollectedResearch: len(researchMinutes),
		ExpectedDailyClose: 1, CollectedDailyClose: 1,
		MissingMinutes:    missing(expectedMinuteTimes(), minutes),
		MissingResearch:   missing(expectedResearchTimes(), researchMinutes),
		MissingDailyClose: []string{}, CompactedAt: &now,
	}
	if err := upsertQuality(ctx, tx, summary); err != nil {
		return err
	}
	if err := refreshArchiveManifest(ctx, tx, snapshot.TradeDate); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SaveStockArchive(ctx context.Context, runID string, snapshot graymarket.RankSnapshot, points []graymarket.MoneyPoint) error {
	if snapshot.RankType != graymarket.RankStock || len(snapshot.Records) == 0 {
		return fmt.Errorf("incomplete stock archive: records=%d points=%d", len(snapshot.Records), len(points))
	}
	if snapshot.SnapshotAt.Format("15:04") != "15:00" {
		return fmt.Errorf("stock close snapshot_at must be 15:00, got %s", snapshot.SnapshotAt.Format("15:04"))
	}
	records := stockArchiveRecords(snapshot.Records)
	if len(records) == 0 {
		return fmt.Errorf("incomplete stock archive: no eligible records from %d identities", len(snapshot.Records))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A rerun starts a fresh attempt. The collector supplies the eligible
	// research universe; degraded archives intentionally have no daily quote.
	if _, err := tx.ExecContext(ctx, `DELETE FROM stock_research_5m WHERE trade_date=?`, snapshot.TradeDate); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stock_kline_source WHERE trade_date=?`, snapshot.TradeDate); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM rank_snapshot WHERE trade_date=? AND snapshot_kind='daily_close' AND rank_type='stock'`, snapshot.TradeDate); err != nil {
		return err
	}
	if err := deleteRawResponseDay(ctx, tx, snapshot.TradeDate, graymarket.SnapshotDailyClose, graymarket.RankStock); err != nil {
		return err
	}
	expectedKlineStocks := len(quoteAvailableRecords(records))
	type stockKey struct {
		market int64
		code   string
	}
	eligible := make(map[stockKey]struct{}, len(snapshot.Records))
	for _, record := range records {
		eligible[stockKey{market: record.Market, code: record.Code}] = struct{}{}
	}
	if err := insertRecords(ctx, tx, "rank_snapshot", runID, snapshot.TradeDate, string(graymarket.SnapshotDailyClose), records); err != nil {
		return err
	}
	for _, page := range snapshot.RawPages {
		if err := insertRawPage(ctx, tx, runID, snapshot.SnapshotAt, graymarket.SnapshotDailyClose, snapshot.RankType, page); err != nil {
			return err
		}
	}
	for _, point := range points {
		minuteIndex, ok := researchMinuteIndex(point.SnapshotAt)
		if !ok || point.TradeDate != snapshot.TradeDate || point.RankType != graymarket.RankStock {
			return fmt.Errorf("invalid stock money point %s %s", point.Code, point.SnapshotAt)
		}
		if _, ok := eligible[stockKey{market: point.Market, code: point.Code}]; !ok {
			continue
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO stock_research_5m
(trade_date,minute_index,market,code,money_rank,dark_money,regular_money,main_money_inflow,money_available)
VALUES (?,?,?,?,?,?,?,?,?)
ON CONFLICT(trade_date,minute_index,market,code) DO UPDATE SET
money_rank=excluded.money_rank,dark_money=excluded.dark_money,
	regular_money=excluded.regular_money,main_money_inflow=excluded.main_money_inflow,money_available=1`, point.TradeDate, minuteIndex, point.Market, point.Code, point.Rank,
			point.DarkMoney, point.RegularMoney, point.MainMoneyInflow, 1)
		if err != nil {
			return err
		}
	}
	// Do not materialize unavailable funding points. A row is now an observed
	// money point; SaveStockKlines may add a row later when only the K-line was
	// available for that minute.
	var klineRows, moneyRows int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(money_available),0) FROM stock_research_5m WHERE trade_date=?`, snapshot.TradeDate).Scan(&moneyRows); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stock_research_5m WHERE trade_date=? AND kline_available=1`, snapshot.TradeDate).Scan(&klineRows); err != nil {
		return err
	}
	now := formatTimestamp(time.Now())
	_, err = tx.ExecContext(ctx, `INSERT INTO stock_archive_quality
(trade_date,expected_stocks,expected_points,expected_kline_stocks,money_rows,kline_rows,daily_close_rows,daily_kline_rows,money_archived_at,updated_at)
VALUES (?,?,48,?,?,?,?,?,?,?)
ON CONFLICT(trade_date) DO UPDATE SET expected_stocks=excluded.expected_stocks,expected_points=48,
expected_kline_stocks=excluded.expected_kline_stocks,money_rows=excluded.money_rows,kline_rows=excluded.kline_rows,
daily_close_rows=excluded.daily_close_rows,daily_kline_rows=excluded.daily_kline_rows,
money_archived_at=excluded.money_archived_at,
kline_archived_at=CASE WHEN excluded.kline_rows=excluded.expected_kline_stocks*excluded.expected_points
THEN coalesce(stock_archive_quality.kline_archived_at,excluded.updated_at) ELSE NULL END,
updated_at=excluded.updated_at`,
		snapshot.TradeDate, len(records), expectedKlineStocks, moneyRows, klineRows, len(records), expectedKlineStocks, now, now)
	if err != nil {
		return err
	}
	if err := refreshArchiveManifest(ctx, tx, snapshot.TradeDate); err != nil {
		return err
	}
	return tx.Commit()
}

// Incremental batches stay private until every candidate has 48 points. The
// final transaction publishes the replacement and its quality together.
func (s *Store) SaveBoardArchiveBatch(ctx context.Context, runID string, snapshot graymarket.RankSnapshot, points []graymarket.MoneyPoint, first, final bool) error {
	if snapshot.RankType != graymarket.RankIndustry && snapshot.RankType != graymarket.RankConcept {
		return fmt.Errorf("invalid board rank type %s", snapshot.RankType)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := stageMoneyArchive(ctx, tx, runID, snapshot, snapshot.Records, points, first, final); err != nil {
		return err
	}
	if !final {
		return tx.Commit()
	}
	if err := replaceArchiveClose(ctx, tx, runID, snapshot, snapshot.Records); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM board_money_5m WHERE trade_date=? AND rank_type=?`, snapshot.TradeDate, string(snapshot.RankType)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO board_money_5m
(run_id,snapshot_at,trade_date,rank_type,rank,market,code,name,dark_money,regular_money,main_money_inflow,money_available,source_time,fetched_at)
SELECT run_id,snapshot_at,trade_date,rank_type,rank,market,code,name,dark_money,regular_money,main_money_inflow,1,source_time,fetched_at
FROM archive_money_stage WHERE run_id=? AND trade_date=? AND rank_type=?`, runID, snapshot.TradeDate, string(snapshot.RankType)); err != nil {
		return err
	}
	if err := finalizeBoardArchiveRanks(ctx, tx, snapshot.TradeDate, snapshot.RankType); err != nil {
		return err
	}
	minutes, err := snapshotMinutes(ctx, tx, "rank_intraday_work", snapshot.TradeDate, snapshot.RankType, "")
	if err != nil {
		return err
	}
	researchMinutes, err := snapshotMinutes(ctx, tx, "board_money_5m", snapshot.TradeDate, snapshot.RankType, "")
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	summary := repository.QualitySummary{TradeDate: snapshot.TradeDate, RankType: snapshot.RankType, ExpectedMinutes: 240, CollectedMinutes: len(minutes), ExpectedResearch: 48, CollectedResearch: len(researchMinutes), ExpectedDailyClose: 1, CollectedDailyClose: 1, MissingMinutes: missing(expectedMinuteTimes(), minutes), MissingResearch: missing(expectedResearchTimes(), researchMinutes), MissingDailyClose: []string{}, CompactedAt: &now}
	if err := upsertQuality(ctx, tx, summary); err != nil {
		return err
	}
	if err := deleteMoneyStage(ctx, tx, runID, snapshot); err != nil {
		return err
	}
	if err := refreshArchiveManifest(ctx, tx, snapshot.TradeDate); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveStockArchiveBatch is the incremental counterpart of SaveStockArchive.
// Only the final, validated transaction can replace an existing archive.
func (s *Store) SaveStockArchiveBatch(ctx context.Context, runID string, snapshot graymarket.RankSnapshot, points []graymarket.MoneyPoint, first, final bool) error {
	if snapshot.RankType != graymarket.RankStock || len(snapshot.Records) == 0 {
		return fmt.Errorf("invalid stock archive batch")
	}
	records := stockArchiveRecords(snapshot.Records)
	if len(records) == 0 {
		return fmt.Errorf("stock archive has no eligible records")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := stageMoneyArchive(ctx, tx, runID, snapshot, records, points, first, final); err != nil {
		return err
	}
	if !final {
		return tx.Commit()
	}
	if err := replaceArchiveClose(ctx, tx, runID, snapshot, records); err != nil {
		return err
	}
	for _, query := range []string{`DELETE FROM stock_research_5m WHERE trade_date=?`, `DELETE FROM stock_kline_source WHERE trade_date=?`} {
		if _, err := tx.ExecContext(ctx, query, snapshot.TradeDate); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO stock_research_5m
(trade_date,minute_index,market,code,money_rank,dark_money,regular_money,main_money_inflow,money_available)
SELECT trade_date,minute_index,market,code,rank,dark_money,regular_money,main_money_inflow,1
FROM archive_money_stage WHERE run_id=? AND trade_date=? AND rank_type='stock'`, runID, snapshot.TradeDate); err != nil {
		return err
	}
	if err := finalizeStockArchiveRanks(ctx, tx, snapshot.TradeDate); err != nil {
		return err
	}
	var moneyRows, klineRows int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(money_available),0) FROM stock_research_5m WHERE trade_date=?`, snapshot.TradeDate).Scan(&moneyRows); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stock_research_5m WHERE trade_date=? AND kline_available=1`, snapshot.TradeDate).Scan(&klineRows); err != nil {
		return err
	}
	now := formatTimestamp(time.Now())
	expected := len(records)
	// daily_close_rows / daily_kline_rows are measured from what actually
	// landed in rank_snapshot: writing the expectation into both sides made
	// the completeness comparisons tautological (no protection against a
	// partial close write).
	var dailyCloseRows, dailyKlineRows int
	if err := tx.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(quote_available),0) FROM rank_snapshot
WHERE trade_date=? AND snapshot_kind='daily_close' AND rank_type='stock'`, snapshot.TradeDate).Scan(&dailyCloseRows, &dailyKlineRows); err != nil {
		return err
	}
	expectedKlineStocks := dailyKlineRows
	if _, err := tx.ExecContext(ctx, `INSERT INTO stock_archive_quality (trade_date,expected_stocks,expected_points,expected_kline_stocks,money_rows,kline_rows,daily_close_rows,daily_kline_rows,money_archived_at,updated_at) VALUES (?,?,48,?,?,?,?,?,?,?) ON CONFLICT(trade_date) DO UPDATE SET expected_stocks=excluded.expected_stocks,expected_points=48,expected_kline_stocks=excluded.expected_kline_stocks,money_rows=excluded.money_rows,kline_rows=excluded.kline_rows,daily_close_rows=excluded.daily_close_rows,daily_kline_rows=excluded.daily_kline_rows,money_archived_at=excluded.money_archived_at,
kline_archived_at=CASE WHEN excluded.kline_rows=excluded.expected_kline_stocks*excluded.expected_points
THEN coalesce(stock_archive_quality.kline_archived_at,excluded.updated_at) ELSE NULL END,
updated_at=excluded.updated_at`, snapshot.TradeDate, expected, expectedKlineStocks, moneyRows, klineRows, dailyCloseRows, dailyKlineRows, now, now); err != nil {
		return err
	}
	if err := deleteMoneyStage(ctx, tx, runID, snapshot); err != nil {
		return err
	}
	if err := refreshArchiveManifest(ctx, tx, snapshot.TradeDate); err != nil {
		return err
	}
	return tx.Commit()
}

// finalizeBoardArchiveRanks recomputes the per-snapshot money rank for the
// complete board universe in memory and writes it back. Only one 5-minute
// slice is held at a time; loading the whole day's archive is unnecessary.
// The derivation matches the pre-streaming implementation: per snapshot,
// dark_money descending, code ascending.
// finalizeBoardArchiveRanks recomputes the per-snapshot money rank with one
// windowed UPDATE per five-minute slice. The previous per-row UPDATE version
// executed tens of thousands of statements inside the final batch
// transaction, dominating the end-of-day wall clock and inflating the WAL.
// Memory stays bounded: SQLite materializes one slice at a time.
func finalizeBoardArchiveRanks(ctx context.Context, tx *sql.Tx, tradeDate string, rankType graymarket.RankType) error {
	snapshots, err := tx.QueryContext(ctx, `SELECT DISTINCT snapshot_at FROM board_money_5m WHERE trade_date=? AND rank_type=? ORDER BY snapshot_at`, tradeDate, string(rankType))
	if err != nil {
		return err
	}
	var snapshotAts []string
	for snapshots.Next() {
		var snapshotAt string
		if err := snapshots.Scan(&snapshotAt); err != nil {
			snapshots.Close()
			return err
		}
		snapshotAts = append(snapshotAts, snapshotAt)
	}
	if err := snapshots.Err(); err != nil {
		snapshots.Close()
		return err
	}
	if err := snapshots.Close(); err != nil {
		return err
	}
	update, err := tx.PrepareContext(ctx, `UPDATE board_money_5m AS target SET rank=ranked.new_rank
FROM (SELECT market, code, ROW_NUMBER() OVER (ORDER BY dark_money DESC, code ASC, market ASC) AS new_rank
      FROM board_money_5m WHERE trade_date=?1 AND rank_type=?2 AND snapshot_at=?3) AS ranked
WHERE target.trade_date=?1 AND target.rank_type=?2 AND target.snapshot_at=?3
  AND target.market=ranked.market AND target.code=ranked.code`)
	if err != nil {
		return err
	}
	defer update.Close()
	for _, snapshotAt := range snapshotAts {
		if _, err := update.ExecContext(ctx, tradeDate, string(rankType), snapshotAt); err != nil {
			return err
		}
	}
	return nil
}

// finalizeStockArchiveRanks is the stock counterpart of
// finalizeBoardArchiveRanks: only one five-minute universe is loaded at a
// time, rather than all 48 slices (up to 256k rows), before sorting.
// finalizeStockArchiveRanks mirrors finalizeBoardArchiveRanks for the stock
// archive: one windowed UPDATE per minute slice instead of ~5000 per-row
// statements per slice. Only money-available rows participate, matching the
// completeness checks.
func finalizeStockArchiveRanks(ctx context.Context, tx *sql.Tx, tradeDate string) error {
	update, err := tx.PrepareContext(ctx, `UPDATE stock_research_5m AS target SET money_rank=ranked.new_rank
FROM (SELECT market, code, ROW_NUMBER() OVER (ORDER BY dark_money DESC, code ASC, market ASC) AS new_rank
      FROM stock_research_5m WHERE trade_date=?1 AND minute_index=?2 AND money_available=1) AS ranked
WHERE target.trade_date=?1 AND target.minute_index=?2 AND target.money_available=1
  AND target.market=ranked.market AND target.code=ranked.code`)
	if err != nil {
		return err
	}
	defer update.Close()
	for minuteIndex := 0; minuteIndex < 48; minuteIndex++ {
		if _, err := update.ExecContext(ctx, tradeDate, minuteIndex); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SaveStockKlines(ctx context.Context, runID string, points []graymarket.StockKlinePoint) error {
	if len(points) == 0 {
		return graymarket.ErrNoData
	}
	filtered := make([]graymarket.StockKlinePoint, 0, len(points))
	for _, point := range points {
		if !bseStock(point.Market, point.Code) {
			filtered = append(filtered, point)
		}
	}
	points = filtered
	if len(points) == 0 {
		return graymarket.ErrNoData
	}
	tradeDate := points[0].TradeDate
	type stockKey struct {
		market int64
		code   string
	}
	pointIndexes := make(map[stockKey]map[int]struct{})
	qualityPoints := make(map[stockKey][]graymarket.StockKlinePoint)
	sources := make(map[stockKey]string)
	fetchedAt := make(map[stockKey]time.Time)
	for _, point := range points {
		minuteIndex, ok := researchMinuteIndex(point.SnapshotAt)
		if !ok || point.TradeDate != tradeDate || point.SnapshotAt.Format("2006-01-02") != tradeDate ||
			point.SnapshotAt.Second() != 0 || point.SnapshotAt.Nanosecond() != 0 || point.Code == "" {
			return fmt.Errorf("invalid stock kline point %s %s", point.Code, point.SnapshotAt)
		}
		if point.Source != "" && point.Source != graymarket.KlineSourceFiveMinute && point.Source != graymarket.KlineSourceFiveMinuteBackfill &&
			point.Source != graymarket.KlineSourceTHSFiveMinute {
			return fmt.Errorf("stock %s kline source %q is not native five-minute data", point.Code, point.Source)
		}
		key := stockKey{market: point.Market, code: point.Code}
		qualityPoints[key] = append(qualityPoints[key], point)
		if pointIndexes[key] == nil {
			pointIndexes[key] = make(map[int]struct{}, 48)
		}
		if _, duplicate := pointIndexes[key][minuteIndex]; duplicate {
			return fmt.Errorf("duplicate stock kline point %s at %s", point.Code, point.SnapshotAt.Format("15:04"))
		}
		pointIndexes[key][minuteIndex] = struct{}{}
		source := point.Source
		if source == "" {
			source = graymarket.KlineSourceUnknown
		}
		if previous := sources[key]; previous != "" && previous != source {
			return fmt.Errorf("stock %s kline batch mixes sources %s and %s", point.Code, previous, source)
		}
		sources[key] = source
		if point.FetchedAt.After(fetchedAt[key]) {
			fetchedAt[key] = point.FetchedAt
		}
	}
	for key, indexes := range pointIndexes {
		if len(indexes) != 48 {
			return fmt.Errorf("incomplete stock kline batch for %s: expected 48 rows, got %d", key.code, len(indexes))
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	eligibleRows, err := tx.QueryContext(ctx, `SELECT market,code FROM rank_snapshot
WHERE trade_date=? AND snapshot_kind='daily_close' AND rank_type='stock' AND quote_available=1`, tradeDate)
	if err != nil {
		return err
	}
	eligibleSet := make(map[stockKey]struct{}, len(pointIndexes))
	for eligibleRows.Next() {
		var key stockKey
		if err := eligibleRows.Scan(&key.market, &key.code); err != nil {
			eligibleRows.Close()
			return err
		}
		eligibleSet[key] = struct{}{}
	}
	if err := eligibleRows.Err(); err != nil {
		eligibleRows.Close()
		return err
	}
	if err := eligibleRows.Close(); err != nil {
		return err
	}
	for key := range pointIndexes {
		if _, ok := eligibleSet[key]; !ok {
			return fmt.Errorf("stock %s is not an eligible daily-close kline candidate", key.code)
		}
	}
	klineStmt, err := tx.PrepareContext(ctx, `INSERT INTO stock_research_5m
(trade_date,minute_index,market,code,money_rank,dark_money,regular_money,main_money_inflow,money_available,
open_price_e4,high_price_e4,low_price_e4,close_price_e4,volume,turnover,amplitude_ppm,change_pct_ppm,
change_value_e4,turnover_rate_ppm,kline_available)
VALUES (?,?,?,?,0,0,0,0,0,?,?,?,?,?,?,?,?,?,?,1)
ON CONFLICT(trade_date,minute_index,market,code) DO UPDATE SET
open_price_e4=excluded.open_price_e4,high_price_e4=excluded.high_price_e4,
low_price_e4=excluded.low_price_e4,close_price_e4=excluded.close_price_e4,
volume=excluded.volume,turnover=excluded.turnover,amplitude_ppm=excluded.amplitude_ppm,
change_pct_ppm=excluded.change_pct_ppm,change_value_e4=excluded.change_value_e4,
turnover_rate_ppm=excluded.turnover_rate_ppm,kline_available=1`)
	if err != nil {
		return err
	}
	defer klineStmt.Close()
	for _, point := range points {
		minuteIndex, _ := researchMinuteIndex(point.SnapshotAt)
		_, err := klineStmt.ExecContext(ctx,
			tradeDate, minuteIndex, point.Market, point.Code, scaleE4(point.OpenPrice), scaleE4(point.HighPrice),
			scaleE4(point.LowPrice), scaleE4(point.ClosePrice), point.Volume, point.Turnover, scalePPM(point.Amplitude),
			scalePPM(point.ChangePct), scaleE4(point.ChangeValue), scalePPM(point.TurnoverRate))
		if err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	sourceStmt, err := tx.PrepareContext(ctx, `INSERT INTO stock_kline_source
(trade_date,market,code,source,point_count,parser_version,fetched_at,run_id)
VALUES (?,?,?,?,?,?,?,?)
ON CONFLICT(trade_date,market,code) DO UPDATE SET source=excluded.source,
point_count=excluded.point_count,parser_version=excluded.parser_version,
fetched_at=excluded.fetched_at,run_id=excluded.run_id`)
	if err != nil {
		return err
	}
	defer sourceStmt.Close()
	for key, indexes := range pointIndexes {
		at := fetchedAt[key]
		if at.IsZero() {
			at = now
		}
		parserVersion := qualityPoints[key][0].ParserVersion
		if parserVersion == "" {
			parserVersion = archiveParserVersion
		}
		if _, err := sourceStmt.ExecContext(ctx,
			tradeDate, key.market, key.code, sources[key], len(indexes), parserVersion,
			formatTimestamp(at), runID); err != nil {
			return err
		}
		if err := saveKlineQuality(ctx, tx, tradeDate, key.market, key.code, qualityPoints[key], at); err != nil {
			return err
		}
	}
	var expectedKlineStocks, expectedPoints, klineRows int
	if err := tx.QueryRowContext(ctx, `SELECT expected_kline_stocks,expected_points FROM stock_archive_quality WHERE trade_date=?`, tradeDate).Scan(&expectedKlineStocks, &expectedPoints); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stock_research_5m WHERE trade_date=? AND kline_available=1`, tradeDate).Scan(&klineRows); err != nil {
		return err
	}
	nowText := formatTimestamp(now)
	var archivedAt any
	if klineRows == expectedKlineStocks*expectedPoints {
		archivedAt = nowText
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stock_archive_quality SET kline_rows=?,kline_archived_at=?,updated_at=? WHERE trade_date=?`, klineRows, archivedAt, nowText, tradeDate); err != nil {
		return err
	}
	if err := refreshArchiveManifest(ctx, tx, tradeDate); err != nil {
		return err
	}
	return tx.Commit()
}

// recordInsertStmt prepares the record INSERT once. Bulk paths (intraday
// minutes, daily-close batches) insert hundreds to thousands of rows per
// transaction, and the pure-Go driver re-parses non-prepared SQL on every
// Exec — statement parsing dominated those loops.
func recordInsertStmt(ctx context.Context, tx *sql.Tx, table string) (*sql.Stmt, error) {
	columns := `run_id,snapshot_at,trade_date,rank_type,rank,market,code,name,quote_time,
	latest_price_raw,open_price,high_price,low_price,close_price,previous_close,change_value,change_pct,
	volume,turnover,turnover_rate,amplitude,quote_available,money_available,dark_money,regular_money,main_money_inflow,dark_activity,dark_inflow_ratio,
up_count,flat_count,down_count,leader_name,leader_code,source_version,source_sort_flag,source_descending,fetched_at`
	count := 37
	if table == "rank_snapshot" {
		columns = `run_id,snapshot_at,trade_date,requested_date,snapshot_kind,rank_type,rank,market,code,name,quote_time,
	latest_price_raw,open_price,high_price,low_price,close_price,previous_close,change_value,change_pct,
	volume,turnover,turnover_rate,amplitude,quote_available,money_available,dark_money,regular_money,main_money_inflow,dark_activity,dark_inflow_ratio,
up_count,flat_count,down_count,leader_name,leader_code,source_version,source_sort_flag,source_descending,fetched_at`
		count = 39
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", count), ",")
	return tx.PrepareContext(ctx, "INSERT OR REPLACE INTO "+table+" ("+columns+") VALUES ("+placeholders+")")
}

func recordInsertArgs(table, runID, requestedDate, snapshotKind string, record graymarket.RankRecord) []any {
	args := []any{
		runID, formatTimestamp(record.SnapshotAt), record.TradeDate,
	}
	if table == "rank_snapshot" {
		args = append(args, requestedDate, snapshotKind)
	}
	return append(args,
		string(record.RankType), record.Rank, record.Market, record.Code, record.Name, record.QuoteTime,
		record.LatestPriceRaw, record.OpenPrice, record.HighPrice, record.LowPrice, record.ClosePrice, record.PreviousClose,
		record.ChangeValue, record.ChangePct, record.Volume, record.Turnover, record.TurnoverRate, record.Amplitude,
		boolInt(record.QuoteAvailable), boolInt(record.MoneyAvailable),
		record.DarkMoney, record.RegularMoney, record.MainMoneyInflow,
		record.DarkActivity, record.DarkInflowRatio, record.UpCount, record.FlatCount, record.DownCount,
		record.LeaderName, record.LeaderCode, record.SourceVersion, record.SourceSortFlag, boolInt(record.SourceDescending),
		formatTimestamp(record.FetchedAt),
	)
}

func insertRecords(ctx context.Context, tx *sql.Tx, table, runID, requestedDate, snapshotKind string, records []graymarket.RankRecord) error {
	stmt, err := recordInsertStmt(ctx, tx, table)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, record := range records {
		if _, err := stmt.ExecContext(ctx, recordInsertArgs(table, runID, requestedDate, snapshotKind, record)...); err != nil {
			return err
		}
	}
	return nil
}

func insertRawPage(ctx context.Context, tx *sql.Tx, runID string, snapshotAt time.Time, kind graymarket.SnapshotKind, rankType graymarket.RankType, page graymarket.RawPage) error {
	compressed, err := compress(page.Body)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO raw_response
(run_id,snapshot_at,snapshot_kind,rank_type,page,content_encoding,compression,body,fetched_at)
VALUES (?,?,?,?,?,?,?,?,?)`, runID, formatTimestamp(snapshotAt), string(kind), string(rankType), page.Page,
		page.ContentEncoding, "gzip", compressed, formatTimestamp(page.FetchedAt))
	return err
}

func compress(body []byte) ([]byte, error) {
	var output bytes.Buffer
	writer := gzip.NewWriter(&output)
	if _, err := writer.Write(body); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func (s *Store) CompactResearch(ctx context.Context, tradeDate string) ([]repository.QualitySummary, error) {
	var workRows int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM rank_intraday_work WHERE trade_date=?", tradeDate).Scan(&workRows); err != nil {
		return nil, err
	}
	if workRows == 0 {
		existing, err := s.Quality(ctx, tradeDate)
		if err != nil {
			return existing, err
		}
		if len(existing) == 2 && existing[0].CollectedDailyClose == 1 && existing[1].CollectedDailyClose == 1 && len(existing[0].MissingDailyClose) == 0 && len(existing[1].MissingDailyClose) == 0 {
			return existing, nil
		}
		return existing, fmt.Errorf("no intraday work is available to create the 15:00 daily close snapshot")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	summaries := make([]repository.QualitySummary, 0, 2)
	closeComplete := true
	for _, rankType := range []graymarket.RankType{graymarket.RankIndustry, graymarket.RankConcept} {
		minutes, err := snapshotMinutes(ctx, tx, "rank_intraday_work", tradeDate, rankType, "")
		if err != nil {
			return nil, err
		}
		researchMinutes := filterResearchMinutes(minutes)
		closeMinutes := filterDailyCloseMinutes(minutes)
		missingMinutes := missing(expectedMinuteTimes(), minutes)
		missingResearch := missing(expectedResearchTimes(), researchMinutes)
		missingDailyClose := missing(expectedDailyCloseTimes(), closeMinutes)

		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO board_money_5m (
run_id,snapshot_at,trade_date,rank_type,rank,market,code,name,dark_money,regular_money,main_money_inflow,
money_available,source_time,fetched_at)
SELECT run_id,snapshot_at,trade_date,rank_type,rank,market,code,name,dark_money,regular_money,main_money_inflow,
money_available,CAST(CASE WHEN quote_time GLOB '[0-9]*' THEN quote_time ELSE '0' END AS INTEGER),fetched_at
FROM rank_intraday_work
WHERE trade_date=? AND rank_type=?
AND CAST(strftime('%M', snapshot_at, '+8 hours') AS INTEGER) % 5 = 0
AND ((strftime('%H:%M', snapshot_at, '+8 hours') BETWEEN '09:35' AND '11:30')
OR (strftime('%H:%M', snapshot_at, '+8 hours') BETWEEN '13:05' AND '15:00'))`, tradeDate, string(rankType))
		if err != nil {
			return nil, fmt.Errorf("compact %s: %w", rankType, err)
		}

		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO rank_snapshot (
run_id,snapshot_at,trade_date,requested_date,snapshot_kind,rank_type,rank,market,code,name,quote_time,
latest_price_raw,change_pct,money_available,dark_money,regular_money,main_money_inflow,dark_activity,dark_inflow_ratio,
up_count,flat_count,down_count,leader_name,leader_code,source_version,source_sort_flag,source_descending,fetched_at)
SELECT run_id,snapshot_at,trade_date,trade_date,'daily_close',rank_type,rank,market,code,name,quote_time,
latest_price_raw,change_pct,money_available,dark_money,regular_money,main_money_inflow,dark_activity,dark_inflow_ratio,
up_count,flat_count,down_count,leader_name,leader_code,source_version,source_sort_flag,source_descending,fetched_at
FROM rank_intraday_work
WHERE trade_date=? AND rank_type=? AND strftime('%H:%M', snapshot_at, '+8 hours')='15:00'`, tradeDate, string(rankType))
		if err != nil {
			return nil, fmt.Errorf("archive %s daily close: %w", rankType, err)
		}

		summary := repository.QualitySummary{
			TradeDate:           tradeDate,
			RankType:            rankType,
			ExpectedMinutes:     240,
			CollectedMinutes:    len(minutes),
			ExpectedResearch:    48,
			CollectedResearch:   len(researchMinutes),
			ExpectedDailyClose:  1,
			CollectedDailyClose: len(closeMinutes),
			MissingMinutes:      missingMinutes,
			MissingResearch:     missingResearch,
			MissingDailyClose:   missingDailyClose,
			CompactedAt:         &now,
		}
		if err := upsertQuality(ctx, tx, summary); err != nil {
			return nil, err
		}
		if len(missingDailyClose) > 0 {
			closeComplete = false
		}
		summaries = append(summaries, summary)
	}
	// Research points, the 15:00 board closes, quality summaries, and cleanup
	// are one atomic unit. A failed transaction therefore leaves work rows
	// available for a safe retry.
	if closeComplete {
		if _, err := tx.ExecContext(ctx, "DELETE FROM rank_intraday_work WHERE trade_date=?", tradeDate); err != nil {
			return nil, fmt.Errorf("cleanup compacted intraday data: %w", err)
		}
	}
	if err := refreshArchiveManifest(ctx, tx, tradeDate); err != nil {
		return nil, fmt.Errorf("refresh compacted archive manifest: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if !closeComplete {
		return summaries, fmt.Errorf("15:00 daily close snapshot is missing; intraday work retained for retry: %s", formatMissingDailyClose(summaries))
	}
	return summaries, nil
}

func formatMissingDailyClose(summaries []repository.QualitySummary) string {
	missingTypes := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		if len(summary.MissingDailyClose) > 0 {
			missingTypes = append(missingTypes, string(summary.RankType))
		}
	}
	return strings.Join(missingTypes, ",")
}

// boardArchiveCompleteSQL returns a predicate mirroring HasBoardArchive's
// completion criteria for one rank type, correlated on date_value: every
// daily-close board must have exactly 48 distinct five-minute points.
func boardArchiveCompleteSQL(rankType string) string {
	return `(SELECT count(*) FROM rank_snapshot close_check WHERE close_check.trade_date=date_value
	AND close_check.snapshot_kind='daily_close' AND close_check.rank_type='` + rankType + `')>0
	AND (SELECT count(*) FROM rank_snapshot close_check WHERE close_check.trade_date=date_value
	AND close_check.snapshot_kind='daily_close' AND close_check.rank_type='` + rankType + `'
	AND close_check.code IN (
	    SELECT money_check.code FROM board_money_5m money_check
	    WHERE money_check.trade_date=date_value AND money_check.rank_type='` + rankType + `'
	    AND money_check.money_available=1
	    GROUP BY money_check.code
	    HAVING count(DISTINCT money_check.snapshot_at)=48
	))=
	(SELECT count(*) FROM rank_snapshot close_check WHERE close_check.trade_date=date_value
	AND close_check.snapshot_kind='daily_close' AND close_check.rank_type='` + rankType + `')`
}

func (s *Store) CleanupArchivedIntraday(ctx context.Context, beforeDate string) error {
	if parsed, err := time.Parse("2006-01-02", beforeDate); err != nil || parsed.Format("2006-01-02") != beforeDate {
		return fmt.Errorf("invalid intraday cleanup date %q", beforeDate)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Board minute work is independently disposable once that board type's
	// actual 48-slot funds and close archive is complete. A stock K-line gap
	// or the other board type cannot hold it indefinitely. Cold duplicates
	// are pruned by the offline maintenance tool under the storage lock.
	for _, rankType := range []string{"industry", "concept"} {
		complete := `quality.trade_date<? AND quality.rank_type=?
		AND quality.expected_research=48 AND quality.collected_research=48
		AND quality.expected_daily_close=1 AND quality.collected_daily_close=1
		AND quality.missing_research_json='[]' AND quality.missing_daily_close_json IN ('[]','null')
		AND ` + strings.ReplaceAll(boardArchiveCompleteSQL(rankType), "date_value", "quality.trade_date")
		// Evaluate archive completeness once per date, rather than repeating
		// full board checks for every retained one-minute row.
		rows, err := tx.QueryContext(ctx, `SELECT quality.trade_date FROM research_quality quality WHERE `+complete+
			` ORDER BY quality.trade_date`, beforeDate, rankType)
		if err != nil {
			return err
		}
		var dates []string
		for rows.Next() {
			var day string
			if err := rows.Scan(&day); err != nil {
				rows.Close()
				return err
			}
			dates = append(dates, day)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, day := range dates {
			if _, err := tx.ExecContext(ctx, `DELETE FROM rank_intraday_work WHERE trade_date=? AND rank_type=?`, day, rankType); err != nil {
				return err
			}
			if err := deleteRawResponseDay(ctx, tx, day, graymarket.SnapshotResearch5m, graymarket.RankType(rankType)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func snapshotMinutes(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, table, tradeDate string, rankType graymarket.RankType, kind string) ([]string, error) {
	// Stored timestamps may be offset-aware or normalized to UTC by the
	// SQLite driver. Always compare them in the Shanghai trading timezone.
	query := "SELECT DISTINCT strftime('%H:%M', snapshot_at, '+8 hours') FROM " + table + " WHERE trade_date=? AND rank_type=?"
	args := []any{tradeDate, string(rankType)}
	if kind != "" {
		query += " AND snapshot_kind=?"
		args = append(args, kind)
	}
	query += " ORDER BY 1"
	rows, err := queryer.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		result = append(result, value)
	}
	return result, rows.Err()
}

func filterResearchMinutes(minutes []string) []string {
	var result []string
	for _, minute := range minutes {
		if isResearchMinute(minute) {
			result = append(result, minute)
		}
	}
	return result
}

func isResearchMinute(value string) bool {
	if len(value) != 5 || !((value >= "09:35" && value <= "11:30") || (value >= "13:05" && value <= "15:00")) {
		return false
	}
	minute := int((value[3]-'0')*10 + (value[4] - '0'))
	return minute%5 == 0
}

func filterDailyCloseMinutes(minutes []string) []string {
	for _, minute := range minutes {
		if minute == "15:00" {
			return []string{minute}
		}
	}
	return nil
}

func expectedMinuteTimes() []string {
	return timeRange(9, 31, 11, 30, 1, timeRange(13, 1, 15, 0, 1, nil))
}

func expectedResearchTimes() []string {
	return timeRange(9, 35, 11, 30, 5, timeRange(13, 5, 15, 0, 5, nil))
}

func expectedDailyCloseTimes() []string { return []string{"15:00"} }

func timeRange(startHour, startMinute, endHour, endMinute, step int, tail []string) []string {
	base := time.Date(2000, 1, 1, startHour, startMinute, 0, 0, time.UTC)
	end := time.Date(2000, 1, 1, endHour, endMinute, 0, 0, time.UTC)
	result := make([]string, 0, int(end.Sub(base)/time.Minute)+len(tail)+1)
	for current := base; !current.After(end); current = current.Add(time.Duration(step) * time.Minute) {
		result = append(result, current.Format("15:04"))
	}
	return append(result, tail...)
}

func missing(expected, actual []string) []string {
	seen := make(map[string]struct{}, len(actual))
	for _, value := range actual {
		seen[value] = struct{}{}
	}
	result := make([]string, 0)
	for _, value := range expected {
		if _, ok := seen[value]; !ok {
			result = append(result, value)
		}
	}
	return result
}

func upsertQuality(ctx context.Context, tx *sql.Tx, summary repository.QualitySummary) error {
	// CompactedAt is an optional pointer on the wire type; a nil here would
	// dereference-panic inside the write transaction.
	compactedAt := time.Now().UTC()
	if summary.CompactedAt != nil {
		compactedAt = *summary.CompactedAt
	}
	nonNilSlice := func(items []string) []string {
		if items == nil {
			return []string{}
		}
		return items
	}
	missingMinutes, _ := json.Marshal(nonNilSlice(summary.MissingMinutes))
	missingResearch, _ := json.Marshal(nonNilSlice(summary.MissingResearch))
	missingDailyClose, _ := json.Marshal(nonNilSlice(summary.MissingDailyClose))
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO research_quality
(trade_date,rank_type,expected_minutes,collected_minutes,expected_research,collected_research,
expected_daily_close,collected_daily_close,missing_minutes_json,missing_research_json,missing_daily_close_json,compacted_at)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, summary.TradeDate, string(summary.RankType), summary.ExpectedMinutes, summary.CollectedMinutes,
		summary.ExpectedResearch, summary.CollectedResearch, summary.ExpectedDailyClose, summary.CollectedDailyClose,
		string(missingMinutes), string(missingResearch), string(missingDailyClose), formatTimestamp(compactedAt))
	return err
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func researchMinuteIndex(value time.Time) (int, bool) {
	minutes := value.Hour()*60 + value.Minute()
	switch {
	case minutes >= 9*60+35 && minutes <= 11*60+30 && (minutes-(9*60+35))%5 == 0:
		return (minutes - (9*60 + 35)) / 5, true
	case minutes >= 13*60+5 && minutes <= 15*60 && (minutes-(13*60+5))%5 == 0:
		return 24 + (minutes-(13*60+5))/5, true
	default:
		return 0, false
	}
}

func scaleE4(value float64) int64    { return int64(math.Round(value * 1e4)) }
func scalePPM(value float64) int64   { return int64(math.Round(value * 1e6)) }
func unscaleE4(value int64) float64  { return float64(value) / 1e4 }
func unscalePPM(value int64) float64 { return float64(value) / 1e6 }

var _ repository.Store = (*Store)(nil)

func decompress(body []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

func (s *Store) writeDB() *sql.DB { return s.db }

func (s *Store) readDB() *sql.DB {
	if s.reader != nil {
		return s.reader
	}
	return s.db
}

func sqliteDSN(path string, pragmas ...string) string {
	// A relative path would put the directories into the URI authority
	// component ("file:./data/x.db" parses "./data" as authority); absolute
	// paths keep the whole path inside the opaque part of the URI.
	cleaned := path
	if !strings.HasPrefix(path, "/") {
		if absolute, err := filepath.Abs(path); err == nil {
			cleaned = absolute
		}
	}
	return (&url.URL{Scheme: "file", Path: cleaned, RawQuery: strings.Join(pragmas, "&")}).String()
}

func deleteRawResponseDay(ctx context.Context, execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, tradeDate string, kind graymarket.SnapshotKind, rankType graymarket.RankType) error {
	startBound, endBound, err := shanghaiDayUTCBounds(tradeDate)
	if err != nil {
		return err
	}
	_, err = execer.ExecContext(ctx, `DELETE FROM raw_response
WHERE snapshot_kind=? AND snapshot_at>=? AND snapshot_at<? AND rank_type=?`,
		string(kind), startBound, endBound, string(rankType))
	return err
}

func migrateQualityMissingSlices(db *sql.DB) error {
	var migrated int
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance WHERE name='quality_missing_slices_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE research_quality
SET missing_minutes_json=CASE WHEN missing_minutes_json='null' THEN '[]' ELSE missing_minutes_json END,
    missing_research_json=CASE WHEN missing_research_json='null' THEN '[]' ELSE missing_research_json END,
    missing_daily_close_json=CASE WHEN missing_daily_close_json IS NULL OR (missing_daily_close_json='null' AND collected_daily_close=1) THEN '[]' ELSE missing_daily_close_json END
WHERE missing_minutes_json='null' OR missing_research_json='null' OR missing_daily_close_json IS NULL OR missing_daily_close_json='null'`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at) VALUES ('quality_missing_slices_v1',?)`,
		formatTimestamp(time.Now())); err != nil {
		return err
	}
	return tx.Commit()
}
