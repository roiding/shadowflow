package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/limitup"
	"github.com/roiding/shadowflow/internal/repository"
)

func TestRelationMembershipExcludesLegacyRollingBoardsWithoutManufacturingChanges(testingT *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		testingT.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	const baselineDate, scanDate, changeDate = "2026-11-24", "2026-11-25", "2026-11-26"
	stable := []graymarket.StockBoardRelation{
		testRelation("000001", "银行股", "BK0475", "银行", graymarket.BoardIndustry, 1),
		testRelation("000002", "概念股", "BK7000", "机器人执行器", graymarket.BoardConcept, 2),
	}
	applyTestRelationRun(testingT, store, ctx, "tracked-baseline", baselineDate, stable)
	const rollingCount = 1050
	legacy := make([]graymarket.StockBoardRelation, 0, rollingCount+2)
	for index := range rollingCount {
		legacy = append(legacy, testRelation(fmt.Sprintf("%06d", 300000+index), "榜单股", "BK1633", "昨日高振幅", graymarket.BoardConcept, 3))
	}
	legacy = append(legacy,
		testRelation("000001", "银行股", "BK1633", "东财曾用名", graymarket.BoardConcept, 3),
		testRelation("000002", "概念股", "BK0815", "东财曾用名", graymarket.BoardConcept, 4),
	)
	seedLegacyMembershipBaseline(testingT, store, ctx, baselineDate, legacy)

	unchanged := applyTestRelationRun(testingT, store, ctx, "tracked-unchanged", scanDate, stable)
	if unchanged != (repository.RelationApplyResult{RelationCount: 2}) {
		testingT.Fatalf("first tracked scan caused a baseline reset or spurious delta: %+v", unchanged)
	}
	lastRun, err := store.LastSuccessfulRelationSync(ctx, scanDate)
	if err != nil || lastRun == nil || lastRun.BoardCount != 2 || lastRun.RelationCount != 2 {
		testingT.Fatalf("successful run counts must exclude legacy boards: run=%+v err=%v", lastRun, err)
	}
	changed := applyTestRelationRun(testingT, store, ctx, "tracked-changed", changeDate, []graymarket.StockBoardRelation{
		stable[0], testRelation("000003", "新概念股", "BK7000", "机器人执行器", graymarket.BoardConcept, 2),
	})
	if changed != (repository.RelationApplyResult{RelationCount: 2, AddedCount: 1, RemovedCount: 1}) {
		testingT.Fatalf("legacy boards masked or multiplied a genuine change: %+v", changed)
	}
	for _, table := range []string{"stock_board_relation_baseline", "stock_board_relation_current"} {
		var count int
		err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE board_code IN ('BK1633','BK0815')`).Scan(&count)
		if err != nil || count != len(legacy) {
			testingT.Fatalf("raw %s membership was altered: count=%d err=%v", table, count, err)
		}
	}

	stock, err := store.StockBoardRelations(ctx, "000001", baselineDate)
	if err != nil || len(stock) != 1 || stock[0].BoardCode != "BK0475" {
		testingT.Fatalf("historical stock lookup did not exclude rolling boards: records=%+v err=%v", stock, err)
	}
	stocks, err := store.StockBoardRelationsBatch(ctx, []string{"000001", "000002", "300000"}, baselineDate)
	if err != nil || len(stocks) != 2 || stocks[0].BoardCode != "BK0475" || stocks[1].BoardCode != "BK7000" {
		testingT.Fatalf("historical batch stock lookup did not exclude rolling boards: records=%+v err=%v", stocks, err)
	}
	board, err := store.BoardStockRelations(ctx, graymarket.BoardConcept, "BK1633", baselineDate)
	if err != nil || len(board) != 0 || board == nil {
		testingT.Fatalf("rolling board lookup must return an empty array: records=%+v err=%v", board, err)
	}
	boards, err := store.BoardStockRelationsBatch(ctx, graymarket.BoardConcept, []string{"BK1633", "BK0815", "BK7000"}, changeDate)
	if err != nil || len(boards) != 1 || boards[0].StockCode != "000003" || boards[0].BoardCode != "BK7000" {
		testingT.Fatalf("batch board lookup did not return only the stable current membership: records=%+v err=%v", boards, err)
	}
	counts, documents, err := store.CurrentBoardMembershipStats(ctx)
	if err != nil || documents != 2 || len(counts) != 2 || counts[limitup.BoardThemeKey("industry", "BK0475")] != 1 || counts[limitup.BoardThemeKey("concept", "BK7000")] != 1 {
		testingT.Fatalf("rolling memberships inflated board breadth or its denominator: counts=%v documents=%d err=%v", counts, documents, err)
	}
}

func TestRelationMembershipPreservesLegacyEventsDuringSameDayCorrection(testingT *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		testingT.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	const baselineDate, scanDate = "2026-11-24", "2026-11-25"
	retained := testRelation("000001", "初始股名", "BK7000", "机器人执行器", graymarket.BoardConcept, 1)
	removed := testRelation("000004", "旧成员", "BK7000", "机器人执行器", graymarket.BoardConcept, 1)
	applyTestRelationRun(testingT, store, ctx, "tracked-baseline", baselineDate, []graymarket.StockBoardRelation{retained, removed})
	legacyRemoved := testRelation("300000", "旧榜单股", "BK1633", "昨日高振幅", graymarket.BoardConcept, 2)
	seedLegacyMembershipBaseline(testingT, store, ctx, baselineDate, []graymarket.StockBoardRelation{legacyRemoved})
	execMembershipFixture(testingT, store, ctx, `INSERT INTO stock_board_relation_current
(stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,relation_source,relation_scope,since_date,detected_at,raw_data)
VALUES ('300001',0,'新榜单股','BK0815','东财曾用名','concept',3,?,?,?,?,'{}')`,
		graymarket.RelationSourceQuoteClist, graymarket.RelationScopeBoardConstituents, scanDate, formatTimestamp(time.Now()))
	execMembershipFixture(testingT, store, ctx, `INSERT INTO stock_board_relation_change
(effective_date,change_type,stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,relation_source,relation_scope,detected_at,run_id,raw_data)
SELECT ?,CASE board_code WHEN 'BK1633' THEN 'removed' ELSE 'added' END,stock_code,stock_market,stock_name,
board_code,board_name,board_type,source_order,relation_source,relation_scope,detected_at,'legacy-scan',raw_data
FROM stock_board_relation_current WHERE board_code IN ('BK1633','BK0815')`, scanDate)
	execMembershipFixture(testingT, store, ctx, `DELETE FROM stock_board_relation_current WHERE board_code='BK1633'`)

	intermediate := testRelation("000002", "中间成员", "BK7000", "机器人执行器", graymarket.BoardConcept, 1)
	first := applyTestRelationRun(testingT, store, ctx, "tracked-first", scanDate, []graymarket.StockBoardRelation{intermediate, removed})
	if first.AddedCount != 1 || first.RemovedCount != 1 {
		testingT.Fatalf("first tracked scan reported legacy events as current changes: %+v", first)
	}
	rejectMembershipFixture(testingT, store, ctx, "mixed-stage", scanDate, []graymarket.StockBoardRelation{intermediate, legacyRemoved})
	legacyAdded := testRelation("300002", "榜单股", "BK0815", "东财曾用名", graymarket.BoardConcept, 3)
	rejectMembershipFixture(testingT, store, ctx, "dynamic-only", scanDate, []graymarket.StockBoardRelation{legacyAdded})
	unchanged, err := store.RelationChanges(ctx, scanDate, graymarket.BoardConcept)
	if err != nil || len(unchanged) != 2 || unchanged[0].StockCode != "000002" || unchanged[1].StockCode != "000001" {
		testingT.Fatalf("rejected staged rows altered published changes or exposed legacy rows: changes=%+v err=%v", unchanged, err)
	}

	retained.StockName = "更新股名"
	added := testRelation("000003", "新成员", "BK7000", "机器人执行器", graymarket.BoardConcept, 1)
	corrected := applyTestRelationRun(testingT, store, ctx, "tracked-correction", scanDate, []graymarket.StockBoardRelation{retained, added})
	if corrected != (repository.RelationApplyResult{RelationCount: 2, AddedCount: 1, RemovedCount: 1}) {
		testingT.Fatalf("same-day correction did not replace just the tracked net delta: %+v", corrected)
	}
	changes, err := store.RelationChanges(ctx, scanDate, "")
	if err != nil || len(changes) != 2 || changes[0].StockCode != "000003" || changes[0].ChangeType != graymarket.RelationAdded || changes[1].StockCode != "000004" || changes[1].ChangeType != graymarket.RelationRemoved {
		testingT.Fatalf("public history did not isolate the corrected stable delta: changes=%+v err=%v", changes, err)
	}
	var rawEvents int
	err = store.db.QueryRowContext(ctx, `SELECT count(*) FROM stock_board_relation_change
WHERE effective_date=? AND run_id='legacy-scan' AND ((board_code='BK1633' AND stock_code='300000' AND change_type='removed')
OR (board_code='BK0815' AND stock_code='300001' AND change_type='added'))`, scanDate).Scan(&rawEvents)
	if err != nil || rawEvents != 2 {
		testingT.Fatalf("legacy raw changes were rewritten: count=%d err=%v", rawEvents, err)
	}
	var rawBoard, rawStock, rawSince string
	err = store.db.QueryRowContext(ctx, `SELECT board_code,stock_code,since_date FROM stock_board_relation_current
WHERE board_code IN ('BK1633','BK0815') ORDER BY board_code DESC LIMIT 1`).Scan(&rawBoard, &rawStock, &rawSince)
	if err != nil || rawBoard != "BK0815" || rawStock != "300001" || rawSince != scanDate {
		testingT.Fatalf("legacy current state was undone: board=%s stock=%s since=%s err=%v", rawBoard, rawStock, rawSince, err)
	}
	var retainedSince, retainedName string
	err = store.db.QueryRowContext(ctx, `SELECT since_date,stock_name FROM stock_board_relation_current
WHERE stock_code='000001' AND board_code='BK7000'`).Scan(&retainedSince, &retainedName)
	if err != nil || retainedSince != baselineDate || retainedName != retained.StockName {
		testingT.Fatalf("stable current relation lost its original since_date: since=%s name=%s err=%v", retainedSince, retainedName, err)
	}
}

func TestRelationMembershipRejectsConflictingLegacyCodeEvenWithDifferentMembers(testingT *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		testingT.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	const baselineDate, scanDate = "2026-11-24", "2026-11-25"
	stable := testRelation("000001", "银行股", "BK0475", "银行", graymarket.BoardIndustry, 1)
	applyTestRelationRun(testingT, store, ctx, "unchanged-baseline", baselineDate, []graymarket.StockBoardRelation{stable})
	seedLegacyMembershipBaseline(testingT, store, ctx, baselineDate, []graymarket.StockBoardRelation{
		testRelation("300001", "榜单股", "BK7001", "昨日高振幅", graymarket.BoardConcept, 2),
	})
	proposed := testRelation("000002", "概念股", "BK7001", "机器人执行器", graymarket.BoardConcept, 2)
	rejectMembershipFixture(testingT, store, ctx, "ambiguous-board-code", scanDate, []graymarket.StockBoardRelation{stable, proposed})
	var rawName, rawStock string
	err = store.db.QueryRowContext(ctx, `SELECT board_name,stock_code FROM stock_board_relation_current
WHERE board_code='BK7001'`).Scan(&rawName, &rawStock)
	if err != nil || rawName != "昨日高振幅" || rawStock != "300001" {
		testingT.Fatalf("ambiguous board overwritten: name=%s stock=%s err=%v", rawName, rawStock, err)
	}
}

func seedLegacyMembershipBaseline(testingT *testing.T, store *Store, ctx context.Context, tradeDate string, relations []graymarket.StockBoardRelation) {
	testingT.Helper()
	for index := range relations {
		relations[index].DetectedAt = time.Now().UTC()
	}
	if err := store.StageRelations(ctx, "raw-legacy-fixture", relations); err != nil {
		testingT.Fatal(err)
	}
	execMembershipFixture(testingT, store, ctx, `INSERT INTO stock_board_relation_baseline
(baseline_date,stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,relation_source,relation_scope,detected_at,raw_data)
SELECT ?,stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,relation_source,relation_scope,detected_at,raw_data
FROM stock_board_relation_stage WHERE run_id='raw-legacy-fixture'`, tradeDate)
	execMembershipFixture(testingT, store, ctx, `INSERT INTO stock_board_relation_current
(stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,relation_source,relation_scope,since_date,detected_at,raw_data)
SELECT stock_code,stock_market,stock_name,board_code,board_name,board_type,source_order,relation_source,relation_scope,?,detected_at,raw_data
FROM stock_board_relation_stage WHERE run_id='raw-legacy-fixture'`, tradeDate)
	execMembershipFixture(testingT, store, ctx, `DELETE FROM stock_board_relation_stage WHERE run_id='raw-legacy-fixture'`)
}

func rejectMembershipFixture(testingT *testing.T, store *Store, ctx context.Context, runID, tradeDate string, relations []graymarket.StockBoardRelation) {
	testingT.Helper()
	startedAt := time.Now().UTC()
	if err := store.StartRelationSync(ctx, repository.RelationSyncRun{RunID: runID, TradeDate: tradeDate, Status: repository.RunRunning, StartedAt: startedAt}); err != nil {
		testingT.Fatal(err)
	}
	for index := range relations {
		relations[index].DetectedAt = startedAt
	}
	if err := store.StageRelations(ctx, runID, relations); err != nil {
		testingT.Fatal(err)
	}
	if _, err := store.ApplyRelationScan(ctx, runID, tradeDate, startedAt); !errors.Is(err, repository.ErrRelationScanRejected) {
		testingT.Fatalf("scan %s should be rejected before publishing, got %v", runID, err)
	}
}

func execMembershipFixture(testingT *testing.T, store *Store, ctx context.Context, query string, args ...any) {
	testingT.Helper()
	if _, err := store.db.ExecContext(ctx, query, args...); err != nil {
		testingT.Fatal(err)
	}
}
