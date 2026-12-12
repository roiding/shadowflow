package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/limitup"
	"github.com/roiding/shadowflow/internal/repository"
	"modernc.org/sqlite"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("excluded_membership_board", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		code, _ := args[0].(string)
		name, _ := args[1].(string)
		return int64(boolInt(graymarket.IsExcludedMembershipBoard(graymarket.BoardConcept, code, name))), nil
	})
}

func trackedMembershipSQL(table string) string {
	if table != "" {
		table += "."
	}
	return `CASE WHEN ` + table + `board_type='concept' THEN excluded_membership_board(` + table + `board_code,` + table + `board_name)=0 ELSE 1 END`
}

func (s *Store) StartRelationSync(ctx context.Context, run repository.RelationSyncRun) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO relation_sync_run
(run_id,trade_date,status,board_count,relation_count,added_count,removed_count,baseline_built,
started_at,finished_at,duration_ms,error_code,error_message,lease_until)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, run.RunID, run.TradeDate, string(run.Status), run.BoardCount, run.RelationCount,
		run.AddedCount, run.RemovedCount, boolInt(run.BaselineBuilt), formatTimestamp(run.StartedAt), nil,
		run.DurationMS, run.ErrorCode, run.ErrorMessage, runLeaseUntil(ctx))
	return err
}

func (s *Store) StageRelations(ctx context.Context, runID string, relations []graymarket.StockBoardRelation) error {
	if len(relations) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	statement, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO stock_board_relation_stage
(run_id,stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,detected_at,raw_data) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer statement.Close()
	for _, relation := range relations {
		if relation.StockCode == "" || relation.BoardCode == "" {
			return fmt.Errorf("relation contains an empty stock or board code")
		}
		if relation.BoardType != graymarket.BoardIndustry && relation.BoardType != graymarket.BoardConcept {
			return fmt.Errorf("unsupported board type %q", relation.BoardType)
		}
		if _, err := statement.ExecContext(ctx, runID, relation.StockCode, relation.StockMarket, relation.StockName,
			relation.BoardCode, relation.BoardName, string(relation.BoardType), relation.SourceOrder,
			relation.RelationSource, relation.RelationScope, formatTimestamp(relation.DetectedAt), relation.RawData); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const newerRelationSnapshotSQL = `EXISTS(SELECT 1 FROM relation_sync_run WHERE trade_date>?1 AND status='success')
OR EXISTS(SELECT 1 FROM stock_board_relation_baseline WHERE baseline_date>?1)
OR EXISTS(SELECT 1 FROM stock_board_relation_change WHERE effective_date>?1)`

func (s *Store) ApplyRelationScan(ctx context.Context, runID, tradeDate string, detectedAt time.Time) (repository.RelationApplyResult, error) {
	const minimumRetainedPercent = 90

	var result repository.RelationApplyResult
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	if err := checkRelationRun(ctx, tx, runID, tradeDate); err != nil {
		return result, err
	}
	var newerSnapshot bool
	if err := tx.QueryRowContext(ctx, `SELECT `+newerRelationSnapshotSQL, tradeDate).Scan(&newerSnapshot); err != nil {
		return result, err
	}
	if newerSnapshot {
		return result, fmt.Errorf("%w: a newer relation snapshot is already published", repository.ErrRelationScanRejected)
	}
	var checkpointOwner string
	checkpointErr := tx.QueryRowContext(ctx, `SELECT owner_run_id FROM relation_scan_checkpoint WHERE trade_date=?`, tradeDate).Scan(&checkpointOwner)
	if checkpointErr != nil && checkpointErr != sql.ErrNoRows {
		return result, checkpointErr
	}
	if checkpointErr == nil && checkpointOwner != runID {
		return result, ErrRelationCheckpointLost
	}

	tracked := trackedMembershipSQL("")
	currentTracked := trackedMembershipSQL("current")
	changeTracked := trackedMembershipSQL("change")
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stock_board_relation_stage WHERE run_id=?`, runID).Scan(&result.RelationCount); err != nil {
		return result, err
	}
	if result.RelationCount == 0 {
		return result, fmt.Errorf("%w: relation scan produced no records", repository.ErrRelationScanRejected)
	}
	var boardCount, untrackedBoards, conflictingBoards int
	if err := tx.QueryRowContext(ctx, `SELECT count(DISTINCT staged.board_type || ':' || staged.board_code),
sum(NOT (`+trackedMembershipSQL("staged")+`)),sum(CASE WHEN staged.board_type='concept'
THEN excluded_membership_board(staged.board_code,(SELECT board_name FROM stock_board_relation_current
WHERE board_type='concept' AND board_code=staged.board_code LIMIT 1)) ELSE 0 END)
FROM (SELECT DISTINCT board_type,board_code,board_name FROM stock_board_relation_stage WHERE run_id=?) AS staged`, runID).Scan(&boardCount, &untrackedBoards, &conflictingBoards); err != nil {
		return result, err
	}
	if untrackedBoards != 0 {
		return result, fmt.Errorf("%w: staged rows contain untracked memberships", repository.ErrRelationScanRejected)
	}
	if conflictingBoards != 0 {
		return result, fmt.Errorf("%w: tracked catalog conflicts with preserved membership board codes", repository.ErrRelationScanRejected)
	}
	if checkpointErr == nil {
		var complete, expected int
		if err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(complete),0),COALESCE(sum(relation_count),0)
FROM relation_board_checkpoint WHERE trade_date=? AND `+tracked, tradeDate).Scan(&boardCount, &complete, &expected); err != nil {
			return result, err
		}
		if complete != boardCount || expected != result.RelationCount {
			return result, fmt.Errorf("%w: staged rows do not match the complete checkpoint", repository.ErrRelationScanRejected)
		}
	}
	var hasBaseline bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stock_board_relation_baseline)`).Scan(&hasBaseline); err != nil {
		return result, err
	}

	if !hasBaseline {
		result.BaselineBuilt = true
		_, err = tx.ExecContext(ctx, `INSERT INTO stock_board_relation_baseline
(baseline_date,stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,detected_at,raw_data)
SELECT ?,stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,detected_at,raw_data FROM stock_board_relation_stage WHERE run_id=?`, tradeDate, runID)
		if err != nil {
			return result, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO stock_board_relation_current
(stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,since_date,detected_at,raw_data)
SELECT stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,?,detected_at,raw_data FROM stock_board_relation_stage WHERE run_id=?`, tradeDate, runID)
		if err != nil {
			return result, err
		}
	} else {
		var hasCurrent bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stock_board_relation_current WHERE `+tracked+`)`).Scan(&hasCurrent); err != nil {
			return result, err
		}
		if !hasCurrent {
			return result, fmt.Errorf("%w: relation baseline exists but tracked current state is empty", repository.ErrRelationScanRejected)
		}
		var currentDiffers, stageDiffers bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stock_board_relation_current current
LEFT JOIN stock_board_relation_stage stage ON stage.run_id=? AND stage.stock_code=current.stock_code
AND stage.board_code=current.board_code AND stage.relation_source=current.relation_source
AND stage.relation_scope=current.relation_scope WHERE stage.stock_code IS NULL AND `+currentTracked+`)`, runID).Scan(&currentDiffers); err != nil {
			return result, err
		}
		if !currentDiffers {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stock_board_relation_stage stage
LEFT JOIN stock_board_relation_current current ON current.stock_code=stage.stock_code
AND current.board_code=stage.board_code AND current.relation_source=stage.relation_source
AND current.relation_scope=stage.relation_scope AND `+currentTracked+`
	WHERE stage.run_id=? AND current.stock_code IS NULL)`, runID).Scan(&stageDiffers); err != nil {
				return result, err
			}
		}
		if !currentDiffers && !stageDiffers {
			if err := upsertTrackedRelationCurrent(ctx, tx, runID, tradeDate, result.RelationCount); err != nil {
				return result, err
			}
			return result, finishRelationScan(ctx, tx, runID, tradeDate, detectedAt, boardCount, result)
		}
		// A same-day retry with a different membership set must replace that
		// day's net change set. Restore the state that existed before the
		// earlier attempt (preserving historical since_date), then compare the
		// new complete scan against it.
		if _, err := tx.ExecContext(ctx, `DELETE FROM stock_board_relation_current AS current
WHERE `+currentTracked+` AND EXISTS (SELECT 1 FROM stock_board_relation_change change
WHERE change.effective_date=? AND change.change_type='added'
AND change.stock_code=current.stock_code AND change.board_code=current.board_code
AND change.relation_source=current.relation_source AND change.relation_scope=current.relation_scope
AND `+changeTracked+`)`, tradeDate); err != nil {
			return result, err
		}
		var expectedRestores int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stock_board_relation_change AS change
WHERE change.effective_date=? AND change.change_type='removed' AND `+changeTracked, tradeDate).Scan(&expectedRestores); err != nil {
			return result, err
		}
		if expectedRestores > 0 {
			restored, err := tx.ExecContext(ctx, `INSERT INTO stock_board_relation_current
(stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,since_date,detected_at,raw_data)
SELECT change.stock_code,change.stock_market,change.stock_name,change.board_code,change.board_name,change.board_type,change.source_order,
change.relation_source,change.relation_scope,
COALESCE(
    (SELECT max(prev.effective_date) FROM stock_board_relation_change prev
     WHERE prev.effective_date<change.effective_date AND prev.change_type='added'
       AND prev.stock_code=change.stock_code AND prev.board_code=change.board_code
       AND prev.relation_source=change.relation_source AND prev.relation_scope=change.relation_scope
       AND `+trackedMembershipSQL("prev")+`),
    (SELECT max(base.baseline_date) FROM stock_board_relation_baseline base
     WHERE base.baseline_date<=change.effective_date
       AND base.stock_code=change.stock_code AND base.board_code=change.board_code
       AND base.relation_source=change.relation_source AND base.relation_scope=change.relation_scope
       AND `+trackedMembershipSQL("base")+`),
    change.effective_date
),
change.detected_at,change.raw_data
FROM stock_board_relation_change AS change WHERE change.effective_date=? AND change.change_type='removed'
AND `+changeTracked+`
ON CONFLICT(stock_code,board_code,relation_source,relation_scope) DO UPDATE SET
stock_market=excluded.stock_market,stock_name=excluded.stock_name,board_name=excluded.board_name,
board_type=excluded.board_type,source_order=excluded.source_order,detected_at=excluded.detected_at,
raw_data=excluded.raw_data WHERE `+trackedMembershipSQL("stock_board_relation_current"), tradeDate)
			if err != nil {
				return result, err
			}
			if err := verifyTrackedMembershipWrites(restored, expectedRestores); err != nil {
				return result, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM stock_board_relation_change WHERE effective_date=? AND `+tracked, tradeDate); err != nil {
			return result, err
		}
		var currentCount, currentBoardCount int
		if err := tx.QueryRowContext(ctx, `SELECT count(*),count(DISTINCT board_type || ':' || board_code)
FROM stock_board_relation_current WHERE `+tracked).Scan(&currentCount, &currentBoardCount); err != nil {
			return result, err
		}
		if currentCount >= 1000 && result.RelationCount*100 < currentCount*minimumRetainedPercent {
			return result, fmt.Errorf("%w: relation scan shrank unexpectedly: previous %d records, current %d", repository.ErrRelationScanRejected, currentCount, result.RelationCount)
		}
		if currentBoardCount >= 100 && boardCount*100 < currentBoardCount*minimumRetainedPercent {
			return result, fmt.Errorf("%w: relation board catalog shrank unexpectedly: previous %d boards, current %d", repository.ErrRelationScanRejected, currentBoardCount, boardCount)
		}
		added, err := tx.ExecContext(ctx, `INSERT INTO stock_board_relation_change
(effective_date,change_type,stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,detected_at,run_id,raw_data)
SELECT ?,'added',stage.stock_code,stage.stock_market,stage.stock_name,stage.board_code,stage.board_name,
stage.board_type,stage.source_order,stage.relation_source,stage.relation_scope,?,stage.run_id,stage.raw_data
FROM stock_board_relation_stage stage
LEFT JOIN stock_board_relation_current current ON current.stock_code=stage.stock_code
AND current.board_code=stage.board_code AND current.relation_source=stage.relation_source
AND current.relation_scope=stage.relation_scope AND `+currentTracked+`
WHERE stage.run_id=? AND current.stock_code IS NULL`, tradeDate, formatTimestamp(detectedAt), runID)
		if err != nil {
			return result, err
		}
		addCount, err := added.RowsAffected()
		if err != nil {
			return result, err
		}
		removed, err := tx.ExecContext(ctx, `INSERT INTO stock_board_relation_change
(effective_date,change_type,stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,detected_at,run_id,raw_data)
SELECT ?,'removed',current.stock_code,current.stock_market,current.stock_name,current.board_code,current.board_name,
current.board_type,current.source_order,current.relation_source,current.relation_scope,?,?,current.raw_data
FROM stock_board_relation_current current
LEFT JOIN stock_board_relation_stage stage ON stage.run_id=? AND stage.stock_code=current.stock_code
AND stage.board_code=current.board_code AND stage.relation_source=current.relation_source
AND stage.relation_scope=current.relation_scope WHERE stage.stock_code IS NULL AND `+currentTracked, tradeDate, formatTimestamp(detectedAt), runID, runID)
		if err != nil {
			return result, err
		}
		removeCount, err := removed.RowsAffected()
		if err != nil {
			return result, err
		}
		result.AddedCount, result.RemovedCount = int(addCount), int(removeCount)
		_, err = tx.ExecContext(ctx, `DELETE FROM stock_board_relation_current AS current
WHERE `+currentTracked+` AND NOT EXISTS (SELECT 1 FROM stock_board_relation_stage stage WHERE stage.run_id=?
AND stage.stock_code=current.stock_code AND stage.board_code=current.board_code
AND stage.relation_source=current.relation_source AND stage.relation_scope=current.relation_scope)`, runID)
		if err != nil {
			return result, err
		}
		if err := upsertTrackedRelationCurrent(ctx, tx, runID, tradeDate, result.RelationCount); err != nil {
			return result, err
		}
	}

	return result, finishRelationScan(ctx, tx, runID, tradeDate, detectedAt, boardCount, result)
}

func finishRelationScan(ctx context.Context, tx *sql.Tx, runID, tradeDate string, startedAt time.Time, boardCount int, result repository.RelationApplyResult) error {
	finishedAt := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `UPDATE relation_sync_run SET status='success',lease_until=NULL,board_count=?,relation_count=?,
added_count=?,removed_count=?,baseline_built=?,finished_at=?,duration_ms=?,error_code='',error_message=''
WHERE run_id=?`, boardCount, result.RelationCount, result.AddedCount, result.RemovedCount, boolInt(result.BaselineBuilt),
		formatTimestamp(finishedAt), finishedAt.Sub(startedAt).Milliseconds(), runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stock_board_relation_stage WHERE run_id=?`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM relation_scan_checkpoint WHERE trade_date=? AND owner_run_id=?`, tradeDate, runID); err != nil {
		return err
	}
	return tx.Commit()
}

func upsertTrackedRelationCurrent(ctx context.Context, tx *sql.Tx, runID, tradeDate string, expected int) error {
	writes, err := tx.ExecContext(ctx, `INSERT INTO stock_board_relation_current
(stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,since_date,detected_at,raw_data)
SELECT stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
relation_source,relation_scope,?,detected_at,raw_data FROM stock_board_relation_stage WHERE run_id=?
ON CONFLICT(stock_code,board_code,relation_source,relation_scope) DO UPDATE SET
stock_market=excluded.stock_market,stock_name=excluded.stock_name,board_name=excluded.board_name,
board_type=excluded.board_type,source_order=excluded.source_order,detected_at=excluded.detected_at,raw_data=excluded.raw_data
WHERE `+trackedMembershipSQL("stock_board_relation_current"), tradeDate, runID)
	if err != nil {
		return err
	}
	return verifyTrackedMembershipWrites(writes, expected)
}

func verifyTrackedMembershipWrites(writes sql.Result, expected int) error {
	affected, err := writes.RowsAffected()
	if err != nil {
		return err
	}
	if affected != int64(expected) {
		return fmt.Errorf("%w: tracked scan conflicts with preserved membership rows", repository.ErrRelationScanRejected)
	}
	return nil
}

func (s *Store) FailRelationSync(ctx context.Context, run repository.RelationSyncRun) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var finished any
	if run.FinishedAt != nil {
		finished = formatTimestamp(*run.FinishedAt)
	}
	updated, err := tx.ExecContext(ctx, `UPDATE relation_sync_run SET status=?,board_count=?,relation_count=?,
added_count=?,removed_count=?,baseline_built=?,finished_at=?,duration_ms=?,error_code=?,error_message=?,lease_until=NULL
WHERE run_id=? AND trade_date=? AND status='running'`,
		string(run.Status), run.BoardCount, run.RelationCount, run.AddedCount, run.RemovedCount, boolInt(run.BaselineBuilt),
		finished, run.DurationMS, run.ErrorCode, run.ErrorMessage, run.RunID, run.TradeDate)
	if err != nil {
		return err
	}
	if count, err := updated.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		return ErrRelationCheckpointLost
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stock_board_relation_stage WHERE run_id=?`, run.RunID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) HasSuccessfulRelationSync(ctx context.Context, tradeDate string) (bool, error) {
	var exists int
	err := s.readDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM relation_sync_run
WHERE trade_date=? AND status='success')`, tradeDate).Scan(&exists)
	return exists == 1, err
}

// The relation_sync_run index on (trade_date, started_at DESC) serves every
// query below, so freshness lookups are direct single-row reads rather than
// window scans that a run storm could push the truth out of.

func (s *Store) LastSuccessfulRelationSync(ctx context.Context, asOf string) (*repository.RelationSyncRun, error) {
	return s.relationRunUpTo(ctx, asOf, "status='success'")
}

func (s *Store) LastFailedRelationSyncRun(ctx context.Context, asOf string) (*repository.RelationSyncRun, error) {
	return s.relationRunUpTo(ctx, asOf, "status IN ('failed','partial')")
}

func (s *Store) LastRelationSyncRun(ctx context.Context, asOf string) (*repository.RelationSyncRun, error) {
	return s.relationRunUpTo(ctx, asOf, "")
}

func (s *Store) LastRelationSyncRunForDate(ctx context.Context, tradeDate string) (*repository.RelationSyncRun, error) {
	return s.relationRunForDate(ctx, tradeDate, "")
}

func (s *Store) LastFailedRelationSyncRunForDate(ctx context.Context, tradeDate string) (*repository.RelationSyncRun, error) {
	return s.relationRunForDate(ctx, tradeDate, "status IN ('failed','partial')")
}

func (s *Store) relationRunForDate(ctx context.Context, tradeDate, condition string) (*repository.RelationSyncRun, error) {
	where := "trade_date=?"
	if condition != "" {
		where += " AND " + condition
	}
	rows, err := s.readDB().QueryContext(ctx, relationSyncRunSelect+`FROM relation_sync_run WHERE `+where+`
ORDER BY started_at DESC,run_id DESC LIMIT 1`, tradeDate)
	if err != nil {
		return nil, err
	}
	runs, err := scanRelationSyncRuns(rows)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	return &runs[0], nil
}

func (s *Store) relationRunUpTo(ctx context.Context, asOf, condition string) (*repository.RelationSyncRun, error) {
	where := "trade_date<=?"
	if condition != "" {
		where += " AND " + condition
	}
	rows, err := s.readDB().QueryContext(ctx, relationSyncRunSelect+`FROM relation_sync_run WHERE `+where+`
ORDER BY trade_date DESC,started_at DESC,run_id DESC LIMIT 1`, asOf)
	if err != nil {
		return nil, err
	}
	runs, err := scanRelationSyncRuns(rows)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	return &runs[0], nil
}

func (s *Store) RecentRelationSyncRuns(ctx context.Context, asOf string, limit int) ([]repository.RelationSyncRun, error) {
	if limit <= 0 {
		limit = 1
	}
	rows, err := s.readDB().QueryContext(ctx, relationSyncRunSelect+`FROM relation_sync_run WHERE trade_date<=?
ORDER BY trade_date DESC,started_at DESC,run_id DESC LIMIT ?`, asOf, limit)
	if err != nil {
		return nil, err
	}
	return scanRelationSyncRuns(rows)
}

const relationSyncRunSelect = `SELECT run_id,trade_date,status,board_count,relation_count,
added_count,removed_count,baseline_built,started_at,finished_at,duration_ms,error_code,error_message `

func scanRelationSyncRuns(rows *sql.Rows) ([]repository.RelationSyncRun, error) {
	defer rows.Close()
	result := make([]repository.RelationSyncRun, 0)
	for rows.Next() {
		var run repository.RelationSyncRun
		var status string
		var startedAt string
		var finishedAt any
		var baselineBuilt int
		if err := rows.Scan(&run.RunID, &run.TradeDate, &status, &run.BoardCount, &run.RelationCount,
			&run.AddedCount, &run.RemovedCount, &baselineBuilt, &startedAt, &finishedAt,
			&run.DurationMS, &run.ErrorCode, &run.ErrorMessage); err != nil {
			return nil, err
		}
		run.Status = repository.RunStatus(status)
		run.BaselineBuilt = baselineBuilt == 1
		var parseErr error
		if run.StartedAt, parseErr = time.Parse(timestampLayout, startedAt); parseErr != nil {
			return nil, fmt.Errorf("parse relation run started_at %q: %w", startedAt, parseErr)
		}
		if finishedAt != nil {
			text, ok := finishedAt.(string)
			if !ok {
				return nil, fmt.Errorf("relation run finished_at has unsupported type %T", finishedAt)
			}
			parsed, parseErr := time.Parse(timestampLayout, text)
			if parseErr != nil {
				return nil, fmt.Errorf("parse relation run finished_at %q: %w", text, parseErr)
			}
			run.FinishedAt = &parsed
		}
		result = append(result, run)
	}
	return result, rows.Err()
}

func (s *Store) StockBoardRelations(ctx context.Context, stockCode, asOf string) ([]graymarket.StockBoardRelation, error) {
	return s.StockBoardRelationsBatch(ctx, []string{stockCode}, asOf)
}

func (s *Store) StockBoardRelationsBatch(ctx context.Context, stockCodes []string, asOf string) ([]graymarket.StockBoardRelation, error) {
	return s.relationsByCodes(ctx, asOf, "", stockCodes)
}

func (s *Store) BoardStockRelations(ctx context.Context, boardType graymarket.BoardType, boardCode, asOf string) ([]graymarket.StockBoardRelation, error) {
	return s.BoardStockRelationsBatch(ctx, boardType, []string{boardCode}, asOf)
}

func (s *Store) BoardStockRelationsBatch(ctx context.Context, boardType graymarket.BoardType, boardCodes []string, asOf string) ([]graymarket.StockBoardRelation, error) {
	if boardType == "" {
		return []graymarket.StockBoardRelation{}, nil
	}
	return s.relationsByCodes(ctx, asOf, boardType, boardCodes)
}

func (s *Store) relationsByCodes(ctx context.Context, asOf string, boardType graymarket.BoardType, codes []string) ([]graymarket.StockBoardRelation, error) {
	const batchSize = 400
	unique := make([]string, 0, len(codes))
	for _, code := range codes {
		if code != "" && !graymarket.IsExcludedMembershipBoard(boardType, code, "") {
			unique = append(unique, code)
		}
	}
	if len(unique) == 0 {
		return []graymarket.StockBoardRelation{}, nil
	}
	slices.Sort(unique)
	unique = slices.Compact(unique)
	tx, err := s.readDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var useCurrent bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM relation_sync_run WHERE trade_date<=?1 AND status='success')
AND NOT (`+newerRelationSnapshotSQL+`)`, asOf).Scan(&useCurrent); err != nil {
		return nil, err
	}
	filter, orderBy := "stock_code", "stock_code,board_type,source_order,board_code"
	if boardType != "" {
		filter, orderBy = "board_type=? AND board_code", "board_code,stock_code"
	}
	result := make([]graymarket.StockBoardRelation, 0, len(unique)*2)
	for chunk := range slices.Chunk(unique, batchSize) {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk)+1)
		if boardType != "" {
			args = append(args, string(boardType))
		}
		for _, code := range chunk {
			args = append(args, code)
		}
		relations, err := readRelationBatch(ctx, tx, asOf, useCurrent, filter+" IN ("+placeholders+")", args, orderBy)
		if err != nil {
			return nil, err
		}
		result = append(result, relations...)
	}
	return result, nil
}

// CurrentBoardMembershipStats returns the current stored board breadth used
// only to weight Eastmoney fallback labels. It does not scan upstream.
func (s *Store) CurrentBoardMembershipStats(ctx context.Context) (map[string]int, int, error) {
	rows, err := s.readDB().QueryContext(ctx, `SELECT board_type,board_code,board_name,stock_code
FROM stock_board_relation_current
WHERE NOT (stock_market=0 AND stock_code LIKE '92%')
ORDER BY board_type,board_code,stock_code`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	counts := make(map[string]int)
	stocks := make(map[string]struct{}, 4096)
	var lastBoardType, lastBoardCode, lastBoardName, lastStockCode string
	var lastExcluded bool
	var boardCount int
	flushBoard := func() {
		if lastBoardCode != "" && boardCount > 0 {
			counts[limitup.BoardThemeKey(lastBoardType, lastBoardCode)] = boardCount
		}
	}
	for rows.Next() {
		var boardType, boardCode, boardName, stockCode string
		if err := rows.Scan(&boardType, &boardCode, &boardName, &stockCode); err != nil {
			return nil, 0, err
		}
		if boardType != lastBoardType || boardCode != lastBoardCode {
			flushBoard()
			lastBoardType, lastBoardCode, lastBoardName = boardType, boardCode, boardName
			lastStockCode = ""
			boardCount = 0
			lastExcluded = graymarket.IsExcludedMembershipBoard(graymarket.BoardType(boardType), boardCode, boardName)
		} else if boardName != lastBoardName {
			lastBoardName = boardName
			lastExcluded = graymarket.IsExcludedMembershipBoard(graymarket.BoardType(boardType), boardCode, boardName)
		}
		if lastExcluded {
			continue
		}
		if stockCode != lastStockCode {
			lastStockCode = stockCode
			boardCount++
			stocks[stockCode] = struct{}{}
		}
	}
	flushBoard()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return counts, len(stocks), nil
}

func readRelationBatch(ctx context.Context, tx *sql.Tx, asOf string, useCurrent bool, filter string, filterArgs []any, orderBy string) ([]graymarket.StockBoardRelation, error) {
	if useCurrent {
		rows, err := tx.QueryContext(ctx, `SELECT stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
       relation_source,relation_scope,since_date,detected_at,raw_data
FROM stock_board_relation_current WHERE `+filter+` AND `+trackedMembershipSQL("")+` ORDER BY `+orderBy, filterArgs...)
		if err != nil {
			return nil, err
		}
		return scanRelations(rows)
	}
	query := `WITH selected_baseline AS (
    SELECT max(baseline_date) AS baseline_date FROM stock_board_relation_baseline WHERE baseline_date<=?
), events AS (
    SELECT baseline_date AS effective_date,'added' AS change_type,stock_code,stock_market,stock_name,
           board_code,board_name,board_type,source_order,relation_source,relation_scope,detected_at,raw_data
    FROM stock_board_relation_baseline WHERE baseline_date=(SELECT baseline_date FROM selected_baseline) AND (` + filter + `)
    UNION ALL
    SELECT effective_date,change_type,stock_code,stock_market,stock_name,board_code,board_name,board_type,
           source_order,relation_source,relation_scope,detected_at,raw_data
    FROM stock_board_relation_change
    WHERE effective_date>=(SELECT baseline_date FROM selected_baseline) AND effective_date<=? AND (` + filter + `)
), latest AS (
    SELECT *,row_number() OVER (PARTITION BY stock_code,board_code,relation_source,relation_scope
                                ORDER BY effective_date DESC,detected_at DESC) AS event_rank
    FROM events
)
SELECT stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,
       relation_source,relation_scope,effective_date,detected_at,raw_data
FROM latest WHERE event_rank=1 AND change_type='added' AND ` + trackedMembershipSQL("") + ` ORDER BY ` + orderBy
	args := []any{asOf}
	args = append(args, filterArgs...)
	args = append(args, asOf)
	args = append(args, filterArgs...)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return scanRelations(rows)
}

func (s *Store) RelationChanges(ctx context.Context, tradeDate string, boardType graymarket.BoardType) ([]graymarket.StockBoardRelationChange, error) {
	where := "effective_date=? AND " + trackedMembershipSQL("")
	args := []any{tradeDate}
	if boardType != "" {
		where += " AND board_type=?"
		args = append(args, string(boardType))
	}
	rows, err := s.readDB().QueryContext(ctx, `SELECT stock_code,stock_market,stock_name,board_code,board_name,
board_type,source_order,relation_source,relation_scope,effective_date,detected_at,raw_data,change_type,run_id
FROM stock_board_relation_change WHERE `+where+` ORDER BY change_type,board_type,board_code,stock_code`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]graymarket.StockBoardRelationChange, 0)
	for rows.Next() {
		var item graymarket.StockBoardRelationChange
		var boardTypeValue, detectedAt, changeType string
		if err := rows.Scan(&item.StockCode, &item.StockMarket, &item.StockName, &item.BoardCode, &item.BoardName,
			&boardTypeValue, &item.SourceOrder, &item.RelationSource, &item.RelationScope, &item.EffectiveDate,
			&detectedAt, &item.RawData, &changeType, &item.RunID); err != nil {
			return nil, err
		}
		item.BoardType = graymarket.BoardType(boardTypeValue)
		item.ChangeType = graymarket.RelationChangeType(changeType)
		var parseErr error
		if item.DetectedAt, parseErr = time.Parse(timestampLayout, detectedAt); parseErr != nil {
			return nil, fmt.Errorf("parse relation detected_at %q: %w", detectedAt, parseErr)
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func scanRelations(rows *sql.Rows) ([]graymarket.StockBoardRelation, error) {
	defer rows.Close()
	result := make([]graymarket.StockBoardRelation, 0)
	for rows.Next() {
		var item graymarket.StockBoardRelation
		var boardType, detectedAt string
		if err := rows.Scan(&item.StockCode, &item.StockMarket, &item.StockName, &item.BoardCode, &item.BoardName,
			&boardType, &item.SourceOrder, &item.RelationSource, &item.RelationScope, &item.EffectiveDate,
			&detectedAt, &item.RawData); err != nil {
			return nil, err
		}
		item.BoardType = graymarket.BoardType(boardType)
		var parseErr error
		if item.DetectedAt, parseErr = time.Parse(timestampLayout, detectedAt); parseErr != nil {
			return nil, fmt.Errorf("parse relation detected_at %q: %w", detectedAt, parseErr)
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
