package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/roiding/shadowflow/internal/repository"
)

func (s *Store) SealArchiveRevision(ctx context.Context, tradeDate, revisionID string) (repository.ArchiveRevision, error) {
	if tradeDate == "" || strings.TrimSpace(revisionID) == "" {
		return repository.ArchiveRevision{}, errors.New("trade date and revision id are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return repository.ArchiveRevision{}, err
	}
	defer tx.Rollback()

	if existing, found, err := archiveRevisionByID(ctx, tx, revisionID); err != nil {
		return repository.ArchiveRevision{}, err
	} else if found && existing.TradeDate != tradeDate {
		return repository.ArchiveRevision{}, fmt.Errorf("revision %s belongs to %s", revisionID, existing.TradeDate)
	}

	manifest, err := scanArchiveManifest(tx.QueryRowContext(ctx, `SELECT trade_date,status,
industry_close_rows,industry_money_rows,concept_close_rows,concept_money_rows,
stock_close_rows,stock_money_rows,stock_kline_rows,stock_daily_kline_rows,
expected_stock_rows,expected_stock_kline_rows,code_count,code_set_sha256,
kline_source_counts_json,darktrade_contract,darktradetick_contract,stock_kline_contract,
parser_version,validation_errors_json,completed_at,updated_at,'',0
FROM daily_archive_manifest WHERE trade_date=?`, tradeDate))
	if errors.Is(err, sql.ErrNoRows) {
		return repository.ArchiveRevision{}, fmt.Errorf("%w: %s", repository.ErrArchiveIncomplete, tradeDate)
	}
	if err != nil {
		// A scan failure (corrupt JSON column, bad timestamp) is a real error;
		// reporting it as ErrArchiveIncomplete would hide the root cause from
		// the collector logs and make the sealing failure undiagnosable.
		return repository.ArchiveRevision{}, err
	}
	if manifest.Status != archiveManifestCompleted {
		return repository.ArchiveRevision{}, fmt.Errorf("%w: %s", repository.ErrArchiveIncomplete, tradeDate)
	}

	var previous sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT revision_id FROM daily_archive_current WHERE trade_date=?`, tradeDate).Scan(&previous); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return repository.ArchiveRevision{}, err
	}
	revisionNo := 1
	var current repository.ArchiveRevision
	needsInsert := true
	if previous.Valid {
		var found bool
		current, found, err = archiveRevisionByID(ctx, tx, previous.String)
		if err != nil {
			return repository.ArchiveRevision{}, err
		}
		if !found {
			return repository.ArchiveRevision{}, fmt.Errorf("current archive revision %s is missing", revisionID)
		}
		revisionNo = current.RevisionNo + 1
	}

	contentSHA256, err := hashArchiveData(ctx, tx, tradeDate)
	if err != nil {
		return repository.ArchiveRevision{}, err
	}
	manifest.CurrentRevisionID = revisionID
	manifest.RevisionNo = revisionNo
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return repository.ArchiveRevision{}, err
	}
	// K-line completion and sealing are separate commits. Retrying a seal is
	// necessary after interruption, but unchanged archives need no new analytics.
	if current.RevisionID != "" && current.ContentSHA256 == contentSHA256 {
		var refreshed bool
		current, refreshed, err = archiveRevisionByID(ctx, tx, current.RevisionID)
		if err != nil {
			return repository.ArchiveRevision{}, err
		}
		if !refreshed {
			return repository.ArchiveRevision{}, fmt.Errorf("current archive revision %s is missing", revisionID)
		}
		needsInsert = false
		revisionID = current.RevisionID
		revisionNo = current.RevisionNo
		manifest.CurrentRevisionID = current.RevisionID
		manifest.RevisionNo = current.RevisionNo
		manifestJSON, err = json.Marshal(manifest)
		if err != nil {
			return repository.ArchiveRevision{}, err
		}
		var ready int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM daily_feature_set WHERE revision_id=? AND feature_version=?)`, current.RevisionID, dailyFeatureVersion).Scan(&ready); err != nil {
			return repository.ArchiveRevision{}, err
		}
		if ready == 1 {
			// Revalidation can refresh the manifest timestamp without changing
			// archive content. Keep the seal bound to that validated generation.
			if _, err := tx.ExecContext(ctx, `UPDATE daily_archive_revision SET manifest_json=? WHERE revision_id=?`, string(manifestJSON), current.RevisionID); err != nil {
				return repository.ArchiveRevision{}, err
			}
			return current, tx.Commit()
		}
		// Same content but a previous build never completed: rebuild in place
		// for this revision without creating a new version.
		needsInsert = false
		revisionID = current.RevisionID
	}
	if needsInsert && current.RevisionID != "" {
		// Content changed, so the old revision must survive untouched: raw
		// tables are keyed by trade date and mutable, and the content hash on
		// the revision row is the only claim of what the revision contained.
		// Rewriting it in place silently invalidated every label and feature
		// that referenced it.
		if revisionID == current.RevisionID {
			revisionID = fmt.Sprintf("%s-r%03d", current.RevisionID, revisionNo)
		}
		manifest.CurrentRevisionID = revisionID
		manifest.RevisionNo = revisionNo
		manifestJSON, err = json.Marshal(manifest)
		if err != nil {
			return repository.ArchiveRevision{}, err
		}
		existing, found, err := archiveRevisionByID(ctx, tx, revisionID)
		if err != nil {
			return repository.ArchiveRevision{}, err
		}
		if found {
			if existing.ContentSHA256 != contentSHA256 {
				return repository.ArchiveRevision{}, fmt.Errorf("revision %s already exists with different content", revisionID)
			}
			// Identical content under the derived or requested id is the same
			// revision: keep its identity and creation time, refresh the
			// manifest, and rebuild analytics below if they are missing.
			needsInsert = false
			revisionID = existing.RevisionID
			revisionNo = existing.RevisionNo
			current = existing
			manifest.CurrentRevisionID = revisionID
			manifest.RevisionNo = revisionNo
			manifestJSON, err = json.Marshal(manifest)
			if err != nil {
				return repository.ArchiveRevision{}, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE daily_archive_revision SET manifest_json=? WHERE revision_id=?`, string(manifestJSON), revisionID); err != nil {
				return repository.ArchiveRevision{}, err
			}
		}
	}
	createdAt := time.Now().UTC()
	if needsInsert {
		var previousRevisionID any
		if current.RevisionID != "" {
			previousRevisionID = current.RevisionID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO daily_archive_revision
(revision_id,trade_date,revision_no,previous_revision_id,content_sha256,manifest_json,created_at)
VALUES (?,?,?,?,?,?,?)`,
			revisionID, tradeDate, revisionNo, previousRevisionID, contentSHA256,
			string(manifestJSON), formatTimestamp(createdAt)); err != nil {
			return repository.ArchiveRevision{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO daily_archive_current(trade_date,revision_id,updated_at)
VALUES (?,?,?) ON CONFLICT(trade_date) DO UPDATE SET
revision_id=excluded.revision_id,updated_at=excluded.updated_at`,
		tradeDate, revisionID, formatTimestamp(createdAt)); err != nil {
		return repository.ArchiveRevision{}, err
	}
	// A missing or expired calendar leaves the date-derived features and
	// labels unavailable; it must not block archiving the raw data.
	calendar, _ := s.analyticsCalendar()
	if err := buildAnalyticsForRevision(ctx, tx, calendar, revisionID, tradeDate); err != nil {
		return repository.ArchiveRevision{}, err
	}
	if err := tx.Commit(); err != nil {
		return repository.ArchiveRevision{}, err
	}
	result := repository.ArchiveRevision{
		RevisionID: revisionID, TradeDate: tradeDate, RevisionNo: revisionNo,
		ContentSHA256: contentSHA256, CreatedAt: createdAt,
	}
	if !needsInsert {
		result.ContentSHA256 = current.ContentSHA256
		result.CreatedAt = current.CreatedAt
		result.PreviousRevision = current.PreviousRevision
	} else if current.RevisionID != "" {
		result.PreviousRevision = current.RevisionID
	}
	return result, nil
}

func (s *Store) ArchiveRevisions(ctx context.Context, tradeDate string) ([]repository.ArchiveRevision, error) {
	rows, err := s.readDB().QueryContext(ctx, `SELECT revision_id,trade_date,revision_no,
coalesce(previous_revision_id,''),content_sha256,created_at
FROM daily_archive_revision WHERE trade_date=? ORDER BY revision_no DESC`, tradeDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]repository.ArchiveRevision, 0)
	for rows.Next() {
		var item repository.ArchiveRevision
		var createdAt string
		if err := rows.Scan(&item.RevisionID, &item.TradeDate, &item.RevisionNo,
			&item.PreviousRevision, &item.ContentSHA256, &createdAt); err != nil {
			return nil, err
		}
		item.CreatedAt, err = time.Parse(timestampLayout, createdAt)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func archiveRevisionByID(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, revisionID string) (repository.ArchiveRevision, bool, error) {
	var item repository.ArchiveRevision
	var createdAt string
	err := queryer.QueryRowContext(ctx, `SELECT revision_id,trade_date,revision_no,
coalesce(previous_revision_id,''),content_sha256,created_at
FROM daily_archive_revision WHERE revision_id=?`, revisionID).
		Scan(&item.RevisionID, &item.TradeDate, &item.RevisionNo,
			&item.PreviousRevision, &item.ContentSHA256, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return item, false, nil
	}
	if err != nil {
		return item, false, err
	}
	item.CreatedAt, err = time.Parse(timestampLayout, createdAt)
	return item, err == nil, err
}

func archiveTradeDateByRevision(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, revisionID string) (string, error) {
	var tradeDate string
	// Raw research tables are keyed by trade date and mutable: a superseded
	// revision has no replayable data behind it, so resolving it to a date
	// would silently serve newer content under the old revision's identity.
	if err := queryer.QueryRowContext(ctx, `SELECT revision.trade_date FROM daily_archive_revision AS revision
WHERE revision.revision_id=?`, revisionID).Scan(&tradeDate); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: revision %s", repository.ErrNotFound, revisionID)
		}
		return "", err
	}
	var manifestJSON string
	if err := queryer.QueryRowContext(ctx, `SELECT revision.manifest_json
FROM daily_archive_revision AS revision
JOIN daily_archive_current AS current ON current.revision_id=revision.revision_id
WHERE revision.revision_id=?`, revisionID).Scan(&manifestJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: revision %s is superseded", repository.ErrRevisionUnavailable, revisionID)
		}
		return "", err
	}
	var status, liveUpdatedAt string
	if err := queryer.QueryRowContext(ctx, `SELECT status,updated_at
FROM daily_archive_manifest WHERE trade_date=?`, tradeDate).
		Scan(&status, &liveUpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: revision %s has no sealed manifest", repository.ErrRevisionUnavailable, revisionID)
		}
		return "", err
	}
	if status != archiveManifestCompleted {
		return "", fmt.Errorf("%w: revision %s manifest is incomplete", repository.ErrRevisionUnavailable, revisionID)
	}
	var sealed repository.DailyArchiveManifest
	if err := json.Unmarshal([]byte(manifestJSON), &sealed); err != nil {
		return "", fmt.Errorf("decode revision %s manifest: %w", revisionID, err)
	}
	if sealed.UpdatedAt == nil || formatTimestamp(*sealed.UpdatedAt) != liveUpdatedAt {
		return "", fmt.Errorf("%w: revision %s raw content changed after sealing",
			repository.ErrRevisionUnavailable, revisionID)
	}
	return tradeDate, nil
}

func verifyArchiveRevisionContent(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, revisionID, tradeDate string) error {
	var sealedHash string
	if err := queryer.QueryRowContext(ctx, `SELECT content_sha256
FROM daily_archive_revision WHERE revision_id=?`, revisionID).Scan(&sealedHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: revision %s", repository.ErrNotFound, revisionID)
		}
		return err
	}
	currentHash, err := hashArchiveDataWith(ctx, queryer, tradeDate)
	if err != nil {
		return err
	}
	if currentHash != sealedHash {
		return fmt.Errorf("%w: revision %s raw content is dirty",
			repository.ErrRevisionUnavailable, revisionID)
	}
	return nil
}

func hashArchiveData(ctx context.Context, tx *sql.Tx, tradeDate string) (string, error) {
	return hashArchiveDataWith(ctx, tx, tradeDate)
}

func hashArchiveDataWith(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, tradeDate string) (string, error) {
	startBound, endBound, err := shanghaiDayUTCBounds(tradeDate)
	if err != nil {
		return "", err
	}
	digest := sha256.New()
	queries := []struct {
		name  string
		query string
		args  []any
	}{
		{"rank_snapshot", `SELECT snapshot_at,trade_date,requested_date,snapshot_kind,rank_type,rank,market,code,name,
quote_time,latest_price_raw,open_price,high_price,low_price,close_price,previous_close,change_value,
change_pct,volume,turnover,turnover_rate,amplitude,quote_available,money_available,dark_money,regular_money,
main_money_inflow,dark_activity,dark_inflow_ratio,up_count,flat_count,down_count,leader_name,
leader_code,source_version,source_sort_flag,source_descending
FROM rank_snapshot WHERE trade_date=? AND snapshot_kind='daily_close' ORDER BY rank_type,market,code`, []any{tradeDate}},
		{"board_money", `SELECT snapshot_at,trade_date,rank_type,rank,market,code,name,
dark_money,regular_money,main_money_inflow,money_available,source_time
FROM board_money_5m WHERE trade_date=? ORDER BY rank_type,snapshot_at,market,code`, []any{tradeDate}},
		{"stock_research", `SELECT trade_date,minute_index,market,code,money_rank,dark_money,
regular_money,main_money_inflow,money_available,open_price_e4,high_price_e4,low_price_e4,close_price_e4,
volume,turnover,amplitude_ppm,change_pct_ppm,change_value_e4,turnover_rate_ppm,kline_available
FROM stock_research_5m WHERE trade_date=? ORDER BY market,code,minute_index`, []any{tradeDate}},
		{"stock_kline_source", `SELECT trade_date,market,code,source,point_count,parser_version
FROM stock_kline_source WHERE trade_date=? ORDER BY market,code`, []any{tradeDate}},
		// Kline quality evidence participates in the content hash (except
		// the observation timestamp): a re-validated archive is a different
		// archive for revision purposes, and superseding it must mint a new
		// revision instead of quietly keeping the old content hash.
		{"stock_kline_quality", `SELECT market,code,parser_version,validation_status,
source_volume_shares_json,corrections_json FROM stock_kline_quality WHERE trade_date=? ORDER BY market,code`, []any{tradeDate}},
		{"raw_response", `SELECT snapshot_at,snapshot_kind,rank_type,page,content_encoding,
compression,body FROM raw_response WHERE snapshot_kind='daily_close' AND snapshot_at>=? AND snapshot_at<?
ORDER BY snapshot_kind,snapshot_at,rank_type,page`, []any{startBound, endBound}},
	}
	for _, item := range queries {
		if err := hashRows(ctx, queryer, digest, item.name, item.query, item.args...); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func hashRows(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, digest hash.Hash, name, query string, args ...any) error {
	rows, err := queryer.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	fmt.Fprintf(digest, "table:%s\n", name)
	values := make([]any, len(columns))
	destinations := make([]any, len(columns))
	for index := range values {
		destinations[index] = &values[index]
	}
	prefixes := make([][]byte, len(columns))
	for index, col := range columns {
		prefixes[index] = []byte(col + "=")
	}
	scratch := make([]byte, 0, 128)
	zeroByte := [1]byte{0}
	newlineByte := [1]byte{'\n'}
	for rows.Next() {
		if err := rows.Scan(destinations...); err != nil {
			return err
		}
		for index, value := range values {
			_, _ = digest.Write(prefixes[index])
			scratch = writeHashedValue(digest, scratch[:0], value)
			_, _ = digest.Write(zeroByte[:])
		}
		_, _ = digest.Write(newlineByte[:])
	}
	return rows.Err()
}

// writeHashedValue writes the exact byte sequence previously produced by the
// fmt.Fprintf-based hashRows loop while avoiding per-cell reflection and heap
// allocations on the 250k-row daily archive hash path.
func writeHashedValue(digest hash.Hash, scratch []byte, value any) []byte {
	switch typed := value.(type) {
	case int64:
		scratch = append(scratch, "int64:"...)
		scratch = strconv.AppendInt(scratch, typed, 10)
		_, _ = digest.Write(scratch)
	case float64:
		scratch = append(scratch, "float64:"...)
		switch {
		case math.IsNaN(typed):
			scratch = append(scratch, "NaN"...)
		case math.IsInf(typed, 1):
			scratch = append(scratch, "+Inf"...)
		case math.IsInf(typed, -1):
			scratch = append(scratch, "-Inf"...)
		default:
			scratch = strconv.AppendFloat(scratch, typed, 'g', -1, 64)
		}
		_, _ = digest.Write(scratch)
	case string:
		scratch = append(scratch, "s:"...)
		scratch = strconv.AppendInt(scratch, int64(len(typed)), 10)
		scratch = append(scratch, ':')
		_, _ = digest.Write(scratch)
		_, _ = io.WriteString(digest, typed)
	case []byte:
		scratch = append(scratch, "b:"...)
		scratch = strconv.AppendInt(scratch, int64(len(typed)), 10)
		scratch = append(scratch, ':')
		_, _ = digest.Write(scratch)
		_, _ = digest.Write(typed)
	case nil:
		_, _ = digest.Write([]byte("<nil>:<nil>"))
	default:
		fmt.Fprintf(digest, "%T:%v", value, value)
	}
	return scratch
}

func migrateArchiveRevisions(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='archive_revisions_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	rows, err := store.db.Query(`SELECT manifest.trade_date
FROM daily_archive_manifest AS manifest
LEFT JOIN daily_archive_current AS current ON current.trade_date=manifest.trade_date
WHERE manifest.status='complete' AND current.revision_id IS NULL ORDER BY manifest.trade_date`)
	if err != nil {
		return err
	}
	var dates []string
	for rows.Next() {
		var date string
		if err := rows.Scan(&date); err != nil {
			rows.Close()
			return err
		}
		dates = append(dates, date)
	}
	// The done marker below is permanent; a truncated date list must fail the
	// migration instead of being recorded as complete.
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, date := range dates {
		revisionID := "legacy-" + strings.ReplaceAll(date, "-", "")
		if _, err := store.SealArchiveRevision(context.Background(), date, revisionID); err != nil {
			return err
		}
	}
	now := formatTimestamp(time.Now())
	_, err = store.db.Exec(`INSERT INTO database_maintenance(name,completed_at)
VALUES ('archive_revisions_v1',?) ON CONFLICT(name) DO UPDATE SET completed_at=excluded.completed_at`, now)
	return err
}

func migrateLightweightArchiveStorage(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='lightweight_archive_storage_v1')`).Scan(&migrated); err != nil {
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
	for _, table := range []string{
		"rank_snapshot_revision",
		"board_money_revision",
		"stock_research_revision",
		"stock_kline_source_revision",
		"raw_response_revision",
		"board_catalog_snapshot",
	} {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + table); err != nil {
			return err
		}
	}
	now := formatTimestamp(time.Now())
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at)
VALUES ('lightweight_archive_storage_v1',?)`, now); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateRevisionMetadataV2 keeps only revision metadata that still backs the
// current archive or a computed feature/label set. Revisions are batch IDs,
// not archive copies; orphan rows have no data path and only add catalog
// noise. The physical *_revision archive tables were already removed by the
// lightweight migration above.
func migrateRevisionMetadata(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance WHERE name='revision_metadata_v2')`).Scan(&migrated); err != nil {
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
	if _, err := tx.Exec(`DELETE FROM daily_archive_revision AS revision
WHERE NOT EXISTS (SELECT 1 FROM daily_archive_current AS current WHERE current.revision_id=revision.revision_id)
  AND NOT EXISTS (SELECT 1 FROM daily_feature_set AS feature_set WHERE feature_set.revision_id=revision.revision_id)
  AND NOT EXISTS (SELECT 1 FROM daily_feature AS feature WHERE feature.revision_id=revision.revision_id)
  AND NOT EXISTS (SELECT 1 FROM future_return_label AS label WHERE label.signal_revision_id=revision.revision_id OR label.target_revision_id=revision.revision_id)`); err != nil {
		return err
	}
	now := formatTimestamp(time.Now())
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at) VALUES ('revision_metadata_v2',?)`, now); err != nil {
		return err
	}
	return tx.Commit()
}
