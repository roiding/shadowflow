package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
)

func TestRelationBaselineChangesAndAsOfReconstruction(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	day1 := "2026-08-12"
	day2 := "2026-08-13"
	day3 := "2026-08-14"

	baseline := []graymarket.StockBoardRelation{
		testRelation("000001", "平安银行", "BK001", "银行", graymarket.BoardIndustry, 1),
		testRelation("000001", "平安银行", "BK101", "金融科技", graymarket.BoardConcept, 10),
		testRelation("000002", "万科A", "BK002", "房地产开发", graymarket.BoardIndustry, 2),
	}
	result := applyTestRelationRun(t, store, ctx, "run-1", day1, baseline)
	if !result.BaselineBuilt || result.RelationCount != 3 || result.AddedCount != 0 || result.RemovedCount != 0 {
		t.Fatalf("unexpected baseline result: %+v", result)
	}
	if records, err := store.StockBoardRelations(ctx, "000001", "2026-08-11"); err != nil || len(records) != 0 {
		t.Fatalf("relations must not exist before baseline: records=%+v err=%v", records, err)
	}
	if records, err := store.StockBoardRelations(ctx, "000001", day1); err != nil || len(records) != 2 {
		t.Fatalf("baseline reconstruction failed: records=%+v err=%v", records, err)
	}

	result = applyTestRelationRun(t, store, ctx, "run-2", day2, baseline)
	if result.BaselineBuilt || result.AddedCount != 0 || result.RemovedCount != 0 {
		t.Fatalf("unchanged scan wrote changes: %+v", result)
	}
	changes, err := store.RelationChanges(ctx, day2, "")
	if err != nil || len(changes) != 0 {
		t.Fatalf("unchanged day must have no events: changes=%+v err=%v", changes, err)
	}

	changed := []graymarket.StockBoardRelation{
		testRelation("000001", "平安银行股份", "BK001", "银行", graymarket.BoardIndustry, 1),
		testRelation("000002", "万科A", "BK002", "房地产开发", graymarket.BoardIndustry, 2),
		testRelation("000002", "万科A", "BK102", "智慧城市", graymarket.BoardConcept, 11),
	}
	result = applyTestRelationRun(t, store, ctx, "run-3", day3, changed)
	if result.AddedCount != 1 || result.RemovedCount != 1 || result.RelationCount != 3 {
		t.Fatalf("unexpected change result: %+v", result)
	}
	changes, err = store.RelationChanges(ctx, day3, "")
	if err != nil || len(changes) != 2 || changes[0].ChangeType != graymarket.RelationAdded || changes[1].ChangeType != graymarket.RelationRemoved {
		t.Fatalf("unexpected persisted changes: changes=%+v err=%v", changes, err)
	}
	day2Boards, err := store.StockBoardRelations(ctx, "000001", day2)
	if err != nil || len(day2Boards) != 2 {
		t.Fatalf("historical state changed after later sync: records=%+v err=%v", day2Boards, err)
	}
	day3Boards, err := store.StockBoardRelations(ctx, "000001", day3)
	if err != nil || len(day3Boards) != 1 || day3Boards[0].BoardCode != "BK001" {
		t.Fatalf("removed relation still exists at day 3: records=%+v err=%v", day3Boards, err)
	}
	constituents, err := store.BoardStockRelations(ctx, graymarket.BoardConcept, "BK102", day3)
	if err != nil || len(constituents) != 1 || constituents[0].StockCode != "000002" {
		t.Fatalf("added board constituent missing: records=%+v err=%v", constituents, err)
	}

	result = applyTestRelationRun(t, store, ctx, "run-4", day3, changed)
	if result.AddedCount != 0 || result.RemovedCount != 0 {
		t.Fatalf("same-day retry was not idempotent: %+v", result)
	}
	changes, err = store.RelationChanges(ctx, day3, "")
	if err != nil || len(changes) != 2 {
		t.Fatalf("same-day retry duplicated events: changes=%+v err=%v", changes, err)
	}
}

func TestRelationHistoryTracksNewBoardsAndIndustryChanges(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	day1, day2 := "2026-08-18", "2026-08-19"
	baseline := []graymarket.StockBoardRelation{
		testRelation("000001", "平安银行", "BK001", "银行", graymarket.BoardIndustry, 1),
		testRelation("000001", "平安银行", "BK101", "金融科技", graymarket.BoardConcept, 1),
	}
	applyTestRelationRun(t, store, ctx, "baseline-new-boards", day1, baseline)

	changed := []graymarket.StockBoardRelation{
		testRelation("000001", "平安银行", "BK003", "跨行业分类", graymarket.BoardIndustry, 1),
		testRelation("000001", "平安银行", "BK101", "金融科技", graymarket.BoardConcept, 1),
		testRelation("000001", "平安银行", "BK103", "新增概念", graymarket.BoardConcept, 2),
	}
	result := applyTestRelationRun(t, store, ctx, "new-boards", day2, changed)
	if result.AddedCount != 2 || result.RemovedCount != 1 {
		t.Fatalf("unexpected relation changes: %+v", result)
	}
	before, err := store.StockBoardRelations(ctx, "000001", day1)
	if err != nil || len(before) != 2 {
		t.Fatalf("original relations were not retained historically: records=%+v err=%v", before, err)
	}
	after, err := store.StockBoardRelations(ctx, "000001", day2)
	if err != nil || len(after) != 3 {
		t.Fatalf("updated relations were not reconstructed: records=%+v err=%v", after, err)
	}
	seen := make(map[string]bool)
	for _, relation := range after {
		seen[string(relation.BoardType)+":"+relation.BoardCode] = true
	}
	if seen["industry:BK001"] || !seen["industry:BK003"] || !seen["concept:BK103"] {
		t.Fatalf("industry replacement or new concept was lost: records=%+v", after)
	}
}

func TestRelationReadsUseLatestObservationWithoutChangingHistory(testingT *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		testingT.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	const firstDay, latestDay = "2026-11-12", "2026-11-13"
	original := testRelation("000001", "原股名", "BK7000", "原题材", graymarket.BoardConcept, 101)
	applyTestRelationRun(testingT, store, ctx, "original", firstDay, []graymarket.StockBoardRelation{original})
	updated := []graymarket.StockBoardRelation{testRelation("000001", "新股名", "BK7000", "新题材", graymarket.BoardConcept, 110)}
	result := applyTestRelationRun(testingT, store, ctx, "renamed", latestDay, updated)
	if result.AddedCount != 0 || result.RemovedCount != 0 {
		testingT.Fatalf("metadata refresh generated changes: %+v", result)
	}
	check := func(records []graymarket.StockBoardRelation, readErr error) {
		testingT.Helper()
		if readErr != nil || len(records) != 1 || records[0].StockName != updated[0].StockName || records[0].BoardName != updated[0].BoardName ||
			records[0].SourceOrder != updated[0].SourceOrder || !records[0].DetectedAt.Equal(updated[0].DetectedAt) || records[0].EffectiveDate != firstDay {
			testingT.Fatalf("latest observation or original membership date missing: records=%+v err=%v", records, readErr)
		}
	}
	check(store.StockBoardRelations(ctx, original.StockCode, latestDay))
	check(store.BoardStockRelations(ctx, original.BoardType, original.BoardCode, "2026-11-14"))
	check(store.StockBoardRelationsBatch(ctx, []string{original.StockCode}, latestDay))
	check(store.BoardStockRelationsBatch(ctx, original.BoardType, []string{original.BoardCode}, latestDay))
	history, err := store.StockBoardRelations(ctx, original.StockCode, firstDay)
	if err != nil || len(history) != 1 || history[0].StockName != original.StockName || history[0].BoardName != original.BoardName {
		testingT.Fatalf("historical query borrowed later names: records=%+v err=%v", history, err)
	}
}

func TestRelationPublicationRequiresLiveMatchingRun(testingT *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		testingT.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	const day = "2026-11-13"
	baseline := testRelation("000001", "原成员", "BK7000", "机器人", graymarket.BoardConcept, 1)
	applyTestRelationRun(testingT, store, ctx, "baseline", day, []graymarket.StockBoardRelation{baseline})
	for _, attempt := range []struct {
		runID     string
		tradeDate string
		wantErr   error
	}{
		{"missing", day, ErrRelationCheckpointLost},
		{"failed", day, ErrRelationCheckpointLost},
		{"expired", day, ErrRelationCheckpointLost},
		{"mismatched", "2026-11-14", ErrRelationCheckpointLost},
		{"backdated", "2026-11-12", repository.ErrRelationScanRejected},
	} {
		testingT.Run(attempt.runID, func(test *testing.T) {
			if attempt.runID != "missing" {
				checkpointRun(test, store, attempt.runID, attempt.tradeDate)
			}
			publishDate := attempt.tradeDate
			switch attempt.runID {
			case "failed":
				failCheckpointRun(test, store, attempt.runID, day)
			case "expired":
				execMembershipFixture(test, store, ctx, `UPDATE relation_sync_run SET lease_until=? WHERE run_id=?`, formatTimestamp(time.Now().Add(-time.Minute)), attempt.runID)
			case "mismatched":
				publishDate = day
			}
			proposed := testRelation("000002", "错误成员", "BK7000", "机器人", graymarket.BoardConcept, 1)
			if err := store.StageRelations(ctx, attempt.runID, []graymarket.StockBoardRelation{proposed}); err != nil {
				test.Fatal(err)
			}
			if _, err := store.ApplyRelationScan(ctx, attempt.runID, publishDate, time.Now()); !errors.Is(err, attempt.wantErr) {
				test.Fatalf("invalid publication: got %v, want %v", err, attempt.wantErr)
			}
		})
	}
	members, err := store.BoardStockRelations(ctx, baseline.BoardType, baseline.BoardCode, day)
	if err != nil || len(members) != 1 || members[0].StockCode != baseline.StockCode {
		testingT.Fatalf("rejected publication replaced the snapshot: records=%+v err=%v", members, err)
	}
}

func TestStockBoardRelationsBatchChunksLargeInputs(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	tradeDate := "2026-08-20"
	const count = 450
	baseline := make([]graymarket.StockBoardRelation, 0, count)
	codes := make([]string, 0, count+1)
	for index := 0; index < count; index++ {
		code := fmt.Sprintf("%06d", index)
		baseline = append(baseline, testRelation(code, "stock", "BK001", "概念", graymarket.BoardConcept, 1))
		codes = append(codes, code)
	}
	codes = append(codes, codes[0])
	applyTestRelationRun(t, store, ctx, "batch-baseline", tradeDate, baseline)

	relations, err := store.StockBoardRelationsBatch(ctx, codes, tradeDate)
	if err != nil {
		t.Fatal(err)
	}
	if len(relations) != count {
		t.Fatalf("batch query lost or duplicated relations: got %d, want %d", len(relations), count)
	}
	for index, relation := range relations {
		if relation.StockCode != fmt.Sprintf("%06d", index) {
			t.Fatalf("batch result is not sorted and deduplicated at %d: %+v", index, relation)
		}
	}
	empty, err := store.StockBoardRelationsBatch(ctx, nil, tradeDate)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty batch must return a non-nil empty slice: records=%+v err=%v", empty, err)
	}
}

func TestFailedRelationRunDoesNotChangeCurrentState(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	baseline := []graymarket.StockBoardRelation{testRelation("000001", "平安银行", "BK001", "银行", graymarket.BoardIndustry, 1)}
	applyTestRelationRun(t, store, ctx, "baseline", "2026-08-13", baseline)

	startedAt := time.Now().UTC()
	run := repository.RelationSyncRun{RunID: "failed", TradeDate: "2026-08-14", Status: repository.RunRunning, StartedAt: startedAt}
	if err := store.StartRelationSync(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := store.StageRelations(ctx, run.RunID, []graymarket.StockBoardRelation{testRelation("000002", "万科A", "BK002", "房地产开发", graymarket.BoardIndustry, 2)}); err != nil {
		t.Fatal(err)
	}
	finishedAt := time.Now().UTC()
	run.Status, run.FinishedAt, run.ErrorCode, run.ErrorMessage = repository.RunFailed, &finishedAt, "upstream_error", "test failure"
	if err := store.FailRelationSync(ctx, run); err != nil {
		t.Fatal(err)
	}
	records, err := store.StockBoardRelations(ctx, "000001", "2026-08-14")
	if err != nil || len(records) != 1 {
		t.Fatalf("failed run damaged current history: records=%+v err=%v", records, err)
	}
	if records, err := store.StockBoardRelations(ctx, "000002", "2026-08-14"); err != nil || len(records) != 0 {
		t.Fatalf("failed staged data became visible: records=%+v err=%v", records, err)
	}
	var staged int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM stock_board_relation_stage WHERE run_id='failed'`).Scan(&staged); err != nil || staged != 0 {
		t.Fatalf("failed stage was not cleaned: count=%d err=%v", staged, err)
	}
}

func TestRelationChangesOnBaselineDateAreReplayed(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	tradeDate := "2026-08-14"
	baseline := []graymarket.StockBoardRelation{testRelation("000001", "平安银行", "BK001", "银行", graymarket.BoardIndustry, 1)}
	applyTestRelationRun(t, store, ctx, "initial", tradeDate, baseline)
	changed := []graymarket.StockBoardRelation{testRelation("000001", "平安银行", "BK101", "金融科技", graymarket.BoardConcept, 1)}
	applyTestRelationRun(t, store, ctx, "same-day-change", tradeDate, changed)

	relations, err := store.StockBoardRelations(ctx, "000001", tradeDate)
	if err != nil || len(relations) != 1 || relations[0].BoardCode != "BK101" {
		t.Fatalf("same-day events were not applied after baseline: records=%+v err=%v", relations, err)
	}
}

func TestRelationSyncRunQueriesReportStatus(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	base := time.Date(2026, 11, 13, 7, 0, 0, 0, time.UTC)
	for index, tradeDate := range []string{"2026-11-12", "2026-11-13"} {
		startedAt := base.Add(time.Duration(index) * time.Hour)
		run := repository.RelationSyncRun{RunID: fmt.Sprintf("run-%d", index), TradeDate: tradeDate,
			Status: repository.RunRunning, StartedAt: startedAt}
		if err := store.StartRelationSync(ctx, run); err != nil {
			t.Fatal(err)
		}
		relations := []graymarket.StockBoardRelation{
			testRelation("000001", "平安银行", "BK001", "银行", graymarket.BoardIndustry, 1),
		}
		relations[0].DetectedAt = startedAt
		if err := store.StageRelations(ctx, run.RunID, relations); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyRelationScan(ctx, run.RunID, tradeDate, startedAt); err != nil {
			t.Fatal(err)
		}
	}
	failedAt := base.Add(3 * time.Hour)
	failed := repository.RelationSyncRun{RunID: "run-failed", TradeDate: "2026-11-13", Status: repository.RunRunning, StartedAt: failedAt}
	if err := store.StartRelationSync(ctx, failed); err != nil {
		t.Fatal(err)
	}
	finishedAt := failedAt.Add(2 * time.Minute)
	failed.Status = repository.RunFailed
	failed.FinishedAt = &finishedAt
	failed.ErrorCode = "upstream_error"
	failed.ErrorMessage = "constituents unavailable"
	if err := store.FailRelationSync(ctx, failed); err != nil {
		t.Fatal(err)
	}

	lastRun, err := store.LastRelationSyncRun(ctx, "2026-11-13")
	if err != nil || lastRun == nil || lastRun.RunID != "run-failed" || lastRun.Status != repository.RunFailed {
		t.Fatalf("newest run was not returned: run=%+v err=%v", lastRun, err)
	}
	if lastRun.FinishedAt == nil || !lastRun.FinishedAt.Equal(finishedAt) {
		t.Fatalf("finished_at was not round-tripped: %+v", lastRun.FinishedAt)
	}
	lastFailure, err := store.LastFailedRelationSyncRun(ctx, "2026-11-13")
	if err != nil || lastFailure == nil || lastFailure.RunID != "run-failed" {
		t.Fatalf("newest failure was not returned: run=%+v err=%v", lastFailure, err)
	}
	if noFailure, err := store.LastFailedRelationSyncRun(ctx, "2026-11-12"); err != nil || noFailure != nil {
		t.Fatalf("dates before the failure must have no failure: run=%+v err=%v", noFailure, err)
	}
	lastRunForDate, err := store.LastRelationSyncRunForDate(ctx, "2026-11-13")
	if err != nil || lastRunForDate == nil || lastRunForDate.RunID != "run-failed" {
		t.Fatalf("direct latest run lookup failed: run=%+v err=%v", lastRunForDate, err)
	}
	lastFailureForDate, err := store.LastFailedRelationSyncRunForDate(ctx, "2026-11-13")
	if err != nil || lastFailureForDate == nil || lastFailureForDate.RunID != "run-failed" {
		t.Fatalf("direct latest failure lookup failed: run=%+v err=%v", lastFailureForDate, err)
	}
	lastSuccess, err := store.LastSuccessfulRelationSync(ctx, "2026-11-13")
	if err != nil || lastSuccess == nil || lastSuccess.RunID != "run-1" {
		t.Fatalf("newest success was not returned: run=%+v err=%v", lastSuccess, err)
	}
	earlierSuccess, err := store.LastSuccessfulRelationSync(ctx, "2026-11-12")
	if err != nil || earlierSuccess == nil || earlierSuccess.RunID != "run-0" {
		t.Fatalf("point-in-time success must not borrow a later run: run=%+v err=%v", earlierSuccess, err)
	}
	if empty, err := store.LastSuccessfulRelationSync(ctx, "2026-11-11"); err != nil || empty != nil {
		t.Fatalf("dates before any success must return nil: run=%+v err=%v", empty, err)
	}
	recent, err := store.RecentRelationSyncRuns(ctx, "2026-11-13", 10)
	if err != nil || len(recent) != 3 {
		t.Fatalf("unexpected recent runs: runs=%+v err=%v", recent, err)
	}
	if recent[0].RunID != "run-failed" || recent[2].RunID != "run-0" {
		t.Fatalf("recent runs are not newest first: %+v", recent)
	}
}

func TestSameDayRelationRerunReplacesEarlierEvents(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	day1, day2 := "2026-08-18", "2026-08-19"
	first := testRelation("000001", "平安银行", "BK001", "银行", graymarket.BoardIndustry, 1)
	second := testRelation("000001", "平安银行", "BK101", "金融科技", graymarket.BoardConcept, 1)
	applyTestRelationRun(t, store, ctx, "baseline-rerun", day1, []graymarket.StockBoardRelation{first})
	applyTestRelationRun(t, store, ctx, "first-rerun", day2, []graymarket.StockBoardRelation{second})
	result := applyTestRelationRun(t, store, ctx, "second-rerun", day2, []graymarket.StockBoardRelation{first})
	if result.AddedCount != 0 || result.RemovedCount != 0 {
		t.Fatalf("same-day correction should replace earlier events: %+v", result)
	}
	changes, err := store.RelationChanges(ctx, day2, "")
	if err != nil || len(changes) != 0 {
		t.Fatalf("stale same-day events remained: changes=%+v err=%v", changes, err)
	}
	relations, err := store.StockBoardRelations(ctx, "000001", day2)
	if err != nil || len(relations) != 1 || relations[0].BoardCode != "BK001" {
		t.Fatalf("corrected current state was not retained: records=%+v err=%v", relations, err)
	}
}

func TestRelationScanRejectsLargeUnexpectedShrink(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	baseline := make([]graymarket.StockBoardRelation, 0, 1000)
	for index := 0; index < 1000; index++ {
		baseline = append(baseline, testRelation(fmt.Sprintf("%06d", index), "stock", fmt.Sprintf("BK%04d", index%100), "board", graymarket.BoardConcept, index%100))
	}
	applyTestRelationRun(t, store, ctx, "baseline-shrink", "2026-08-18", baseline)
	startedAt := time.Now().UTC()
	run := repository.RelationSyncRun{RunID: "unexpected-shrink", TradeDate: "2026-08-19", Status: repository.RunRunning, StartedAt: startedAt}
	if err := store.StartRelationSync(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := store.StageRelations(ctx, run.RunID, baseline[:899]); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyRelationScan(ctx, run.RunID, run.TradeDate, startedAt); err == nil {
		t.Fatal("unexpected relation shrink was accepted")
	}
	var current int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM stock_board_relation_current`).Scan(&current); err != nil || current != 1000 {
		t.Fatalf("rejected shrink changed current state: count=%d err=%v", current, err)
	}
}

func BenchmarkRelationSnapshotReads(bench *testing.B) {
	store, err := Open(":memory:")
	if err != nil {
		bench.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	const day = "2026-11-13"
	members := make([]graymarket.StockBoardRelation, 0, 20000)
	for board := range 200 {
		boardCode := fmt.Sprintf("BK%04d", 7000+board)
		for member := range 100 {
			stockCode := fmt.Sprintf("%06d", 600000+(board*10+member)%2000)
			members = append(members, testRelation(stockCode, "样本股", boardCode, "智能制造", graymarket.BoardConcept, board+1))
		}
	}
	applyTestRelationRun(bench, store, ctx, "sample", day, members)
	bench.Run("Board", func(bench *testing.B) {
		for bench.Loop() {
			records, err := store.BoardStockRelations(ctx, graymarket.BoardConcept, "BK7000", day)
			if err != nil || len(records) != 100 {
				bench.Fatalf("members=%d err=%v", len(records), err)
			}
		}
	})
	bench.Run("Breadth", func(bench *testing.B) {
		for bench.Loop() {
			counts, documents, err := store.CurrentBoardMembershipStats(ctx)
			if err != nil || documents != 2000 || len(counts) != 200 {
				bench.Fatalf("boards=%d documents=%d err=%v", len(counts), documents, err)
			}
		}
	})
}

func applyTestRelationRun(t testing.TB, store *Store, ctx context.Context, runID, tradeDate string, relations []graymarket.StockBoardRelation) repository.RelationApplyResult {
	t.Helper()
	startedAt := time.Now().UTC()
	run := repository.RelationSyncRun{RunID: runID, TradeDate: tradeDate, Status: repository.RunRunning, StartedAt: startedAt}
	if err := store.StartRelationSync(ctx, run); err != nil {
		t.Fatal(err)
	}
	for index := range relations {
		relations[index].DetectedAt = startedAt
	}
	if err := store.StageRelations(ctx, runID, relations); err != nil {
		t.Fatal(err)
	}
	result, err := store.ApplyRelationScan(ctx, runID, tradeDate, startedAt)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func testRelation(stockCode, stockName, boardCode, boardName string, boardType graymarket.BoardType, order int) graymarket.StockBoardRelation {
	return graymarket.StockBoardRelation{
		StockCode: stockCode, StockName: stockName, BoardCode: boardCode, BoardName: boardName,
		BoardType: boardType, SourceOrder: order, RelationSource: graymarket.RelationSourceQuoteClist,
		RelationScope: graymarket.RelationScopeBoardConstituents, RawData: `{}`,
	}
}
