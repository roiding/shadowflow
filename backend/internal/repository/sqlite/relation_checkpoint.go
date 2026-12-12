package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/limitup"
	"github.com/roiding/shadowflow/internal/repository"
)

const relationCheckpointSchema = `
CREATE TABLE IF NOT EXISTS relation_scan_checkpoint (
    trade_date TEXT PRIMARY KEY,
    catalog_sha256 TEXT NOT NULL,
    owner_run_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS relation_board_checkpoint (
    trade_date TEXT NOT NULL,
    board_type TEXT NOT NULL CHECK(board_type IN ('industry','concept')),
    board_code TEXT NOT NULL,
    board_name TEXT NOT NULL,
    source_order INTEGER NOT NULL,
    complete INTEGER NOT NULL DEFAULT 0 CHECK(complete IN (0,1)),
    relation_count INTEGER NOT NULL DEFAULT 0,
    observed_at TEXT,
    PRIMARY KEY(trade_date,board_type,board_code),
    FOREIGN KEY(trade_date) REFERENCES relation_scan_checkpoint(trade_date) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS relation_checkpoint_member (
    trade_date TEXT NOT NULL,
    board_type TEXT NOT NULL,
    board_code TEXT NOT NULL,
    stock_code TEXT NOT NULL,
    stock_market INTEGER NOT NULL,
    stock_name TEXT NOT NULL,
    relation_source TEXT NOT NULL,
    relation_scope TEXT NOT NULL,
    raw_data TEXT NOT NULL,
    PRIMARY KEY(trade_date,board_type,board_code,stock_code,relation_source,relation_scope),
    FOREIGN KEY(trade_date,board_type,board_code)
      REFERENCES relation_board_checkpoint(trade_date,board_type,board_code) ON DELETE CASCADE
);`

var ErrRelationCheckpointBusy = errors.New("another relation scan still owns this day's checkpoint")
var ErrRelationCheckpointLost = errors.New("relation checkpoint ownership or catalog changed")

func relationBoardKey(board graymarket.Board) string {
	return string(board.Type) + ":" + board.Code
}

// PrepareRelationCheckpoint pins a complete, validated catalog before any
// constituents are fetched. Only complete boards from the same catalog and
// actual date may be resumed. An altered catalog starts a new checkpoint.
func (s *Store) PrepareRelationCheckpoint(ctx context.Context, runID, tradeDate string, boards []graymarket.Board) (map[string]int, error) {
	if len(boards) == 0 {
		return nil, errors.New("relation checkpoint requires a non-empty catalog")
	}
	ordered := append([]graymarket.Board(nil), boards...)
	sort.Slice(ordered, func(i, j int) bool { return relationBoardKey(ordered[i]) < relationBoardKey(ordered[j]) })
	seen := make(map[string]bool, len(ordered))
	for _, board := range ordered {
		if board.Code == "" || board.Type != graymarket.BoardIndustry && board.Type != graymarket.BoardConcept || seen[board.Code] {
			return nil, fmt.Errorf("invalid or repeated relation board %s", board.Code)
		}
		seen[board.Code] = true
	}
	body, err := json.Marshal(ordered)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(append([]byte("eastmoney-board-checkpoint-v1\n"), body...))
	catalogHash := hex.EncodeToString(digest[:])
	tx, err := s.writeDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := checkRelationRun(ctx, tx, runID, tradeDate); err != nil {
		return nil, err
	}
	var savedHash, owner string
	err = tx.QueryRowContext(ctx, `SELECT catalog_sha256,owner_run_id FROM relation_scan_checkpoint WHERE trade_date=?`, tradeDate).Scan(&savedHash, &owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if owner != "" && owner != runID {
		var live int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM relation_sync_run
WHERE run_id=? AND status='running' AND (lease_until IS NULL OR julianday(lease_until)>julianday(?)))`, owner, formatTimestamp(time.Now())).Scan(&live); err != nil {
			return nil, err
		}
		if live != 0 {
			return nil, ErrRelationCheckpointBusy
		}
	}
	if savedHash != catalogHash {
		if _, err := tx.ExecContext(ctx, `DELETE FROM relation_scan_checkpoint WHERE trade_date=?`, tradeDate); err != nil {
			return nil, err
		}
		stamp := formatTimestamp(time.Now())
		if _, err := tx.ExecContext(ctx, `INSERT INTO relation_scan_checkpoint
(trade_date,catalog_sha256,owner_run_id,created_at,updated_at) VALUES (?,?,?,?,?)`, tradeDate, catalogHash, runID, stamp, stamp); err != nil {
			return nil, err
		}
		boardStmt, err := tx.PrepareContext(ctx, `INSERT INTO relation_board_checkpoint
(trade_date,board_type,board_code,board_name,source_order) VALUES (?,?,?,?,?)`)
		if err != nil {
			return nil, err
		}
		defer boardStmt.Close()
		for _, board := range ordered {
			if _, err := boardStmt.ExecContext(ctx, tradeDate, string(board.Type), board.Code, board.Name, board.SourceRank); err != nil {
				return nil, err
			}
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE relation_scan_checkpoint SET owner_run_id=?,updated_at=? WHERE trade_date=?`, runID, formatTimestamp(time.Now()), tradeDate); err != nil {
		return nil, err
	}
	// Past-day live checkpoints must never be carried into a later date.
	if _, err := tx.ExecContext(ctx, `DELETE FROM relation_scan_checkpoint WHERE trade_date<?`, tradeDate); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT board_type,board_code,relation_count FROM relation_board_checkpoint board
WHERE trade_date=? AND complete=1 AND relation_count=(SELECT count(*) FROM relation_checkpoint_member member
WHERE member.trade_date=board.trade_date AND member.board_type=board.board_type AND member.board_code=board.board_code)`, tradeDate)
	if err != nil {
		return nil, err
	}
	completed := make(map[string]int)
	for rows.Next() {
		var boardType, code string
		var count int
		if err := rows.Scan(&boardType, &code, &count); err != nil {
			rows.Close()
			return nil, err
		}
		completed[boardType+":"+code] = count
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return completed, nil
}

func checkRelationRun(ctx context.Context, tx *sql.Tx, runID, tradeDate string) error {
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM relation_sync_run
WHERE run_id=? AND trade_date=? AND status='running' AND (lease_until IS NULL OR julianday(lease_until)>julianday(?)))`,
		runID, tradeDate, formatTimestamp(time.Now())).Scan(&live); err != nil {
		return err
	}
	if live == 0 {
		return ErrRelationCheckpointLost
	}
	return nil
}

func checkRelationCheckpointOwner(ctx context.Context, tx *sql.Tx, runID, tradeDate string) error {
	if err := checkRelationRun(ctx, tx, runID, tradeDate); err != nil {
		return err
	}
	var owner string
	if err := tx.QueryRowContext(ctx, `SELECT owner_run_id FROM relation_scan_checkpoint WHERE trade_date=?`, tradeDate).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRelationCheckpointLost
		}
		return err
	}
	if owner != runID {
		return ErrRelationCheckpointLost
	}
	return nil
}

// SaveRelationBoardCheckpoint commits every member and the complete marker
// together. A failed page never calls this method; a failed DB write rolls the
// whole board back. Even a successfully observed empty board has a marker.
func (s *Store) SaveRelationBoardCheckpoint(ctx context.Context, runID, tradeDate string, board graymarket.Board, relations []graymarket.StockBoardRelation, observedAt time.Time) error {
	if observedAt.IsZero() || observedAt.In(limitup.Shanghai()).Format("2006-01-02") != tradeDate {
		return errors.New("relation board observation time is required")
	}
	tx, err := s.writeDB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkRelationCheckpointOwner(ctx, tx, runID, tradeDate); err != nil {
		return err
	}
	var name string
	var order int
	if err := tx.QueryRowContext(ctx, `SELECT board_name,source_order FROM relation_board_checkpoint
WHERE trade_date=? AND board_type=? AND board_code=?`, tradeDate, string(board.Type), board.Code).Scan(&name, &order); err != nil {
		return fmt.Errorf("checkpoint board is outside the catalog: %w", err)
	}
	if name != board.Name || order != board.SourceRank {
		return ErrRelationCheckpointLost
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM relation_checkpoint_member WHERE trade_date=? AND board_type=? AND board_code=?`, tradeDate, string(board.Type), board.Code); err != nil {
		return err
	}
	statement, err := tx.PrepareContext(ctx, `INSERT INTO relation_checkpoint_member
(trade_date,board_type,board_code,stock_code,stock_market,stock_name,relation_source,relation_scope,raw_data) VALUES (?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer statement.Close()
	for _, relation := range relations {
		if relation.StockCode == "" || relation.BoardCode != board.Code || relation.BoardType != board.Type || relation.RelationSource == "" || relation.RelationScope == "" {
			return fmt.Errorf("invalid member in relation checkpoint for %s", board.Code)
		}
		if _, err := statement.ExecContext(ctx, tradeDate, string(board.Type), board.Code, relation.StockCode, relation.StockMarket, relation.StockName,
			relation.RelationSource, relation.RelationScope, relation.RawData); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE relation_board_checkpoint SET complete=1,relation_count=?,observed_at=?
WHERE trade_date=? AND board_type=? AND board_code=?`, len(relations), formatTimestamp(observedAt), tradeDate, string(board.Type), board.Code); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE relation_scan_checkpoint SET updated_at=? WHERE trade_date=?`, formatTimestamp(time.Now()), tradeDate); err != nil {
		return err
	}
	return tx.Commit()
}

// StageRelationCheckpoint materializes a complete checkpoint under this
// attempt's run ID. Readers still see the previous published membership until
// ApplyRelationScan commits the full replacement.
func (s *Store) StageRelationCheckpoint(ctx context.Context, runID, tradeDate string) error {
	tx, err := s.writeDB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkRelationCheckpointOwner(ctx, tx, runID, tradeDate); err != nil {
		return err
	}
	var total, complete, expected, actual int
	if err := tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(complete),0),COALESCE(sum(relation_count),0)
FROM relation_board_checkpoint WHERE trade_date=?`, tradeDate).Scan(&total, &complete, &expected); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM relation_checkpoint_member WHERE trade_date=?`, tradeDate).Scan(&actual); err != nil {
		return err
	}
	if total == 0 || complete != total || expected != actual {
		return fmt.Errorf("relation checkpoint is incomplete: %d/%d boards, %d/%d members", complete, total, actual, expected)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stock_board_relation_stage WHERE run_id=?`, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO stock_board_relation_stage
(run_id,stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,relation_source,relation_scope,detected_at,raw_data)
SELECT ?,member.stock_code,member.stock_market,member.stock_name,board.board_code,board.board_name,board.board_type,board.source_order,
member.relation_source,member.relation_scope,board.observed_at,member.raw_data
FROM relation_checkpoint_member member JOIN relation_board_checkpoint board
ON member.trade_date=board.trade_date AND member.board_type=board.board_type AND member.board_code=board.board_code
WHERE member.trade_date=?`, runID, tradeDate); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ClearRelationCheckpoint(ctx context.Context, runID, tradeDate string) error {
	_, err := s.writeDB().ExecContext(ctx, `DELETE FROM relation_scan_checkpoint WHERE trade_date=? AND owner_run_id=?`, tradeDate, runID)
	return err
}

func (s *Store) RelationCheckpoint(ctx context.Context, tradeDate string) (*repository.RelationCheckpoint, error) {
	var result repository.RelationCheckpoint
	var first, last sql.NullString
	var updated string
	err := s.readDB().QueryRowContext(ctx, `SELECT scan.trade_date,scan.catalog_sha256,count(board.board_code),
COALESCE(sum(board.complete),0),COALESCE(sum(board.relation_count),0),min(board.observed_at),max(board.observed_at),scan.updated_at
FROM relation_scan_checkpoint scan LEFT JOIN relation_board_checkpoint board ON board.trade_date=scan.trade_date
WHERE scan.trade_date=? GROUP BY scan.trade_date`, tradeDate).Scan(&result.TradeDate, &result.CatalogSHA256, &result.TotalBoards,
		&result.CompletedBoards, &result.RelationCount, &first, &last, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result.UpdatedAt = parseSQLiteTime(updated)
	if first.Valid {
		value := parseSQLiteTime(first.String)
		result.FirstObservedAt = &value
	}
	if last.Valid {
		value := parseSQLiteTime(last.String)
		result.LastObservedAt = &value
	}
	return &result, nil
}
