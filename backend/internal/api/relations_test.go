package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

// relationTestRouter mounts only the handlers owned by this file; the shared
// server.go route table is integrated separately by the coordinating agent.
func relationTestRouter(server *Server) chi.Router {
	router := chi.NewRouter()
	router.Get("/api/v1/relations/status", server.relationSyncStatus)
	router.Get("/api/v1/relations/changes", server.relationChangesWithStatus)
	return router
}

func startTestRelationRun(t *testing.T, store relationRunStore, runID, tradeDate string, success bool) {
	t.Helper()
	ctx := context.Background()
	startedAt := time.Now().UTC().Add(time.Duration(len(runID)) * time.Minute)
	run := repository.RelationSyncRun{RunID: runID, TradeDate: tradeDate, Status: repository.RunRunning, StartedAt: startedAt}
	if err := store.StartRelationSync(ctx, run); err != nil {
		t.Fatal(err)
	}
	if !success {
		finishedAt := startedAt.Add(time.Minute)
		run.Status = repository.RunFailed
		run.FinishedAt = &finishedAt
		run.ErrorCode = "upstream_error"
		run.ErrorMessage = "constituents unavailable"
		if err := store.FailRelationSync(ctx, run); err != nil {
			t.Fatal(err)
		}
		return
	}
	relations := []graymarket.StockBoardRelation{
		{StockCode: "000001", StockName: "平安银行", BoardCode: "BK001", BoardName: "银行", BoardType: graymarket.BoardIndustry,
			SourceOrder: 1, RelationSource: graymarket.RelationSourceQuoteClist, RelationScope: graymarket.RelationScopeBoardConstituents,
			DetectedAt: startedAt, RawData: `{}`},
	}
	if err := store.StageRelations(ctx, runID, relations); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyRelationScan(ctx, runID, tradeDate, startedAt); err != nil {
		t.Fatal(err)
	}
}

type relationRunStore interface {
	StartRelationSync(context.Context, repository.RelationSyncRun) error
	StageRelations(context.Context, string, []graymarket.StockBoardRelation) error
	ApplyRelationScan(context.Context, string, string, time.Time) (repository.RelationApplyResult, error)
	FailRelationSync(context.Context, repository.RelationSyncRun) error
}

func getRelationJSON(t *testing.T, server *Server, target string) map[string]any {
	t.Helper()
	response := httptest.NewRecorder()
	relationTestRouter(server).ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("%s: status=%d body=%s", target, response.Code, response.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("%s: decode response: %v", target, err)
	}
	return payload
}

func TestRelationSyncStatusMarksStaleSnapshot(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	calendar, err := tradingcalendar.NewCalendar(nil, nil, "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	server.calendar = calendar
	startTestRelationRun(t, store, "run-success", "2026-11-12", true)
	startTestRelationRun(t, store, "run-failed", "2026-11-13", false)

	payload := getRelationJSON(t, server, "/api/v1/relations/status?as_of=2026-11-13")
	meta, _ := payload["meta"].(map[string]any)
	if meta["freshness"] != "stale" {
		t.Fatalf("expected stale freshness, got %v", meta["freshness"])
	}
	if meta["last_success_trade_date"] != "2026-11-12" {
		t.Fatalf("unexpected last success date: %v", meta["last_success_trade_date"])
	}
	if meta["stale_trading_days"] != float64(1) {
		t.Fatalf("unexpected stale trading days: %v", meta["stale_trading_days"])
	}
	if meta["stale_trading_days_available"] != true {
		t.Fatalf("covered calendar lag must be available: %v", meta)
	}
	failure, _ := meta["last_failure"].(map[string]any)
	if failure == nil || failure["error_code"] != "upstream_error" {
		t.Fatalf("last failure was not reported: %v", meta["last_failure"])
	}
	data, _ := payload["data"].(map[string]any)
	if data["last_run"] == nil || data["last_success"] == nil {
		t.Fatalf("run summaries missing: %v", data)
	}

	payload = getRelationJSON(t, server, "/api/v1/relations/status?as_of=2026-11-12")
	meta = payload["meta"].(map[string]any)
	if meta["freshness"] != "current" {
		t.Fatalf("as_of covered by the last success must be current, got %v", meta["freshness"])
	}
}

func TestRelationStatusExposesUnpublishedResumeProgress(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	ctx := context.Background()
	day := "2026-11-13"
	run := repository.RelationSyncRun{RunID: "partial-progress", TradeDate: day, Status: repository.RunRunning, StartedAt: time.Now()}
	if err := store.StartRelationSync(ctx, run); err != nil {
		t.Fatal(err)
	}
	boards := []graymarket.Board{{Code: "BK001", Type: graymarket.BoardIndustry}, {Code: "BK101", Type: graymarket.BoardConcept}}
	if _, err := store.PrepareRelationCheckpoint(ctx, run.RunID, day, boards); err != nil {
		t.Fatal(err)
	}
	observed := time.Date(2026, 11, 13, 7, 0, 0, 0, server.location)
	relation := graymarket.StockBoardRelation{StockCode: "000001", BoardCode: "BK001", BoardType: graymarket.BoardIndustry,
		RelationSource: graymarket.RelationSourceQuoteClist, RelationScope: graymarket.RelationScopeBoardConstituents}
	if err := store.SaveRelationBoardCheckpoint(ctx, run.RunID, day, boards[0], []graymarket.StockBoardRelation{relation}, observed); err != nil {
		t.Fatal(err)
	}
	payload := getRelationJSON(t, server, "/api/v1/relations/status?as_of="+day)
	data := payload["data"].(map[string]any)
	checkpoint, _ := data["checkpoint"].(map[string]any)
	if checkpoint == nil || checkpoint["completed_boards"] != float64(1) || checkpoint["total_boards"] != float64(2) || checkpoint["relation_count"] != float64(1) {
		t.Fatalf("resume progress unavailable: %v", data)
	}
	if payload["meta"].(map[string]any)["freshness"] != "no_data" {
		t.Fatalf("partial checkpoint became a successful snapshot: %v", payload)
	}
}

func TestRelationStaleTradingDaysRequireCoverageForEveryDate(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	calendar, err := tradingcalendar.NewCalendar([]string{"2025-10-01", "2027-10-01"}, nil, "2027-12-31")
	if err != nil {
		t.Fatal(err)
	}
	server.calendar = calendar
	lastSuccess, asOf := "2025-12-31", "2027-01-04"
	if !calendar.Covers(lastSuccess) || !calendar.Covers(asOf) {
		t.Fatal("test must have covered endpoints and an uncovered intermediate year")
	}
	if days, available := server.relationStaleTradingDays(lastSuccess, asOf); available || days != 0 {
		t.Fatalf("uncovered intermediate year yielded a numeric lag: days=%d available=%v", days, available)
	}
}

func TestRelationFreshnessLagIsUnknownWithoutCalendarCoverage(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	server.calendar = nil
	startTestRelationRun(t, store, "run-success", "2026-11-12", true)

	payload := getRelationJSON(t, server, "/api/v1/relations/status?as_of=2026-11-13")
	meta := payload["meta"].(map[string]any)
	if value, exists := meta["stale_trading_days"]; !exists || value != nil {
		t.Fatalf("unknown lag must be present as null: %v", meta)
	}
	if meta["stale_trading_days_available"] != false {
		t.Fatalf("nil calendar must not imply daily trading coverage: %v", meta)
	}
}

func TestRelationFreshnessNeverBorrowsASuccessAfterAsOf(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	startTestRelationRun(t, store, "run-later", "2026-11-13", true)

	payload := getRelationJSON(t, server, "/api/v1/relations/status?as_of=2026-11-12")
	meta := payload["meta"].(map[string]any)
	if meta["freshness"] != "no_data" || meta["last_success_trade_date"] != nil {
		t.Fatalf("later success leaked into an earlier as-of response: %v", meta)
	}
	data := payload["data"].(map[string]any)
	if data["last_success"] != nil || data["last_run"] != nil {
		t.Fatalf("later runs leaked into earlier status data: %v", data)
	}
	if recent, ok := data["recent_runs"].([]any); !ok || len(recent) != 0 {
		t.Fatalf("later run records leaked into earlier status data: %v", data["recent_runs"])
	}
}

func TestRelationSyncStatusWithoutAnySuccessIsNoData(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	payload := getRelationJSON(t, server, "/api/v1/relations/status")
	meta := payload["meta"].(map[string]any)
	if meta["freshness"] != "no_data" {
		t.Fatalf("empty store must be no_data, got %v", meta["freshness"])
	}
	if data := payload["data"].(map[string]any); data["last_success"] != nil {
		t.Fatalf("empty store must not report a success: %v", data)
	}
}

func TestRelationChangesDistinguishNoChangesFromFailure(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	startTestRelationRun(t, store, "run-success", "2026-11-12", true)
	// A same-content second scan records success without any change rows.
	startTestRelationRun(t, store, "run-unchanged", "2026-11-13", true)
	startTestRelationRun(t, store, "run-failed", "2026-11-14", false)

	payload := getRelationJSON(t, server, "/api/v1/relations/changes?trade_date=2026-11-13")
	meta := payload["meta"].(map[string]any)
	if meta["sync_status"] != "success" || meta["data_status"] != "no_changes" {
		t.Fatalf("empty change list after a success is not labeled: %v", meta)
	}
	if data, ok := payload["data"].([]any); !ok || len(data) != 0 {
		t.Fatalf("unexpected change rows: %v", payload["data"])
	}

	payload = getRelationJSON(t, server, "/api/v1/relations/changes?trade_date=2026-11-14")
	meta = payload["meta"].(map[string]any)
	if meta["sync_status"] != "failed" || meta["data_status"] != "unknown" {
		t.Fatalf("failed sync day is not labeled: %v", meta)
	}
	failure, _ := meta["last_failure"].(map[string]any)
	if failure == nil || !strings.Contains(fmt.Sprint(failure["error_message"]), "constituents unavailable") {
		t.Fatalf("failure reason missing: %v", meta["last_failure"])
	}

	payload = getRelationJSON(t, server, "/api/v1/relations/changes?trade_date=2026-11-11")
	meta = payload["meta"].(map[string]any)
	if meta["sync_status"] != "no_run" || meta["data_status"] != "unknown" {
		t.Fatalf("date without runs is not labeled: %v", meta)
	}
}

func TestRelationChangesDistinguishRunningFromFailure(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	startedAt := time.Now().UTC()
	run := repository.RelationSyncRun{
		RunID: "run-running", TradeDate: "2026-11-15",
		Status: repository.RunRunning, StartedAt: startedAt,
	}
	if err := store.StartRelationSync(context.Background(), run); err != nil {
		t.Fatal(err)
	}

	payload := getRelationJSON(t, server, "/api/v1/relations/changes?trade_date=2026-11-15")
	meta := payload["meta"].(map[string]any)
	if meta["sync_status"] != "running" || meta["data_status"] != "unknown" {
		t.Fatalf("a running scan must not be reported as a failure: %v", meta)
	}
	if meta["last_failure"] != nil {
		t.Fatalf("a running scan must not report a failure: %v", meta)
	}
	data, ok := payload["data"].([]any)
	if !ok || len(data) != 0 {
		t.Fatalf("unexpected change rows: %v", payload["data"])
	}
}

func TestRelationChangesKeepEarlierSameDaySuccessAfterALaterRetryFails(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	startReceipt := time.Date(2026, 11, 16, 7, 0, 0, 0, time.UTC)
	finishReceipt := startReceipt.Add(time.Minute)
	relation := graymarket.StockBoardRelation{
		StockCode: "000001", StockName: "平安银行", BoardCode: "BK001", BoardName: "银行",
		BoardType: graymarket.BoardIndustry, SourceOrder: 1,
		RelationSource: graymarket.RelationSourceQuoteClist,
		RelationScope:  graymarket.RelationScopeBoardConstituents,
		DetectedAt:     startReceipt, RawData: `{}`,
	}
	if err := store.StartRelationSync(context.Background(), repository.RelationSyncRun{
		RunID: "run-success", TradeDate: "2026-11-16",
		Status: repository.RunRunning, StartedAt: startReceipt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.StageRelations(context.Background(), "run-success", []graymarket.StockBoardRelation{relation}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyRelationScan(context.Background(), "run-success", "2026-11-16", startReceipt); err != nil {
		t.Fatal(err)
	}
	if err := store.StartRelationSync(context.Background(), repository.RelationSyncRun{
		RunID: "run-failed", TradeDate: "2026-11-16",
		Status: repository.RunRunning, StartedAt: startReceipt.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.FailRelationSync(context.Background(), repository.RelationSyncRun{
		RunID: "run-failed", TradeDate: "2026-11-16",
		Status: repository.RunFailed, FinishedAt: &finishReceipt,
		ErrorCode: "upstream_error", ErrorMessage: "constituents unavailable",
	}); err != nil {
		t.Fatal(err)
	}

	payload := getRelationJSON(t, server, "/api/v1/relations/changes?trade_date=2026-11-16")
	meta := payload["meta"].(map[string]any)
	if meta["sync_status"] != "success" || meta["data_status"] != "no_changes" {
		t.Fatalf("later failed retry overwrote a same-day success: %v", meta)
	}
	failure, _ := meta["last_failure"].(map[string]any)
	if failure == nil || failure["error_code"] != "upstream_error" {
		t.Fatalf("retry failure must remain visible without invalidating confirmed data: %v", meta)
	}
	if meta["has_successful_scan"] != true {
		t.Fatalf("successful scan marker missing: %v", meta)
	}
	lastAttempt, _ := meta["last_attempt"].(map[string]any)
	if lastAttempt == nil || lastAttempt["status"] != "failed" {
		t.Fatalf("latest attempt status missing: %v", meta)
	}
}

func TestRelationChangesStatusUsesDirectedSuccessBeyondRunWindow(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	const tradeDate = "2026-11-17"
	startedAt := time.Date(2026, 11, 17, 7, 0, 0, 0, time.UTC)

	run := repository.RelationSyncRun{
		RunID: "old-success", TradeDate: tradeDate,
		Status: repository.RunRunning, StartedAt: startedAt,
	}
	if err := store.StartRelationSync(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	relation := graymarket.StockBoardRelation{
		StockCode: "000001", StockName: "平安银行", BoardCode: "BK001", BoardName: "银行",
		BoardType: graymarket.BoardIndustry, RelationSource: graymarket.RelationSourceQuoteClist,
		RelationScope: graymarket.RelationScopeBoardConstituents, DetectedAt: startedAt, RawData: `{}`,
	}
	if err := store.StageRelations(context.Background(), run.RunID, []graymarket.StockBoardRelation{relation}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyRelationScan(context.Background(), run.RunID, tradeDate, startedAt); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 11; index++ {
		failedAt := startedAt.Add(time.Duration(index+1) * time.Hour)
		failed := repository.RelationSyncRun{
			RunID: "later-failure-" + fmt.Sprint(index), TradeDate: tradeDate,
			Status: repository.RunRunning, StartedAt: failedAt,
		}
		if err := store.StartRelationSync(context.Background(), failed); err != nil {
			t.Fatal(err)
		}
		failed.Status = repository.RunFailed
		failed.ErrorCode = "upstream_error"
		failed.ErrorMessage = "run storm"
		if err := store.FailRelationSync(context.Background(), failed); err != nil {
			t.Fatal(err)
		}
	}

	payload := getRelationJSON(t, server, "/api/v1/relations/changes?trade_date="+tradeDate)
	meta := payload["meta"].(map[string]any)
	if meta["sync_status"] != "success" || meta["data_status"] != "no_changes" || meta["has_successful_scan"] != true {
		t.Fatalf("run window hid a directed same-day success: %v", meta)
	}
	lastAttempt, _ := meta["last_attempt"].(map[string]any)
	if lastAttempt == nil || lastAttempt["status"] != "failed" {
		t.Fatalf("latest attempt was not queried directly: %v", meta)
	}
	if meta["last_failure"] == nil {
		t.Fatalf("latest failure was not queried directly: %v", meta)
	}
}

func TestRelationChangesPartialFailureKeepsReason(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	const tradeDate = "2026-11-18"
	startedAt := time.Date(2026, 11, 18, 7, 0, 0, 0, time.UTC)
	if err := store.StartRelationSync(context.Background(), repository.RelationSyncRun{
		RunID: "partial", TradeDate: tradeDate,
		Status: repository.RunRunning, StartedAt: startedAt,
	}); err != nil {
		t.Fatal(err)
	}
	finishedAt := startedAt.Add(time.Minute)
	if err := store.FailRelationSync(context.Background(), repository.RelationSyncRun{
		RunID: "partial", TradeDate: tradeDate,
		Status: repository.RunPartial, FinishedAt: &finishedAt,
		ErrorCode: "partial_catalog", ErrorMessage: "one catalog page failed",
	}); err != nil {
		t.Fatal(err)
	}

	payload := getRelationJSON(t, server, "/api/v1/relations/changes?trade_date="+tradeDate)
	meta := payload["meta"].(map[string]any)
	if meta["sync_status"] != "failed" || meta["data_status"] != "unknown" {
		t.Fatalf("partial scan was not treated as incomplete: %v", meta)
	}
	failure, _ := meta["last_failure"].(map[string]any)
	if failure == nil || failure["error_message"] != "one catalog page failed" {
		t.Fatalf("partial failure reason was lost: %v", meta)
	}
}

func TestRelationChangesSkippedRunUsesDeclaredNoRunStatus(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	const tradeDate = "2026-11-19"
	startedAt := time.Date(2026, 11, 19, 7, 0, 0, 0, time.UTC)
	if err := store.StartRelationSync(context.Background(), repository.RelationSyncRun{
		RunID: "skipped", TradeDate: tradeDate,
		Status: repository.RunRunning, StartedAt: startedAt,
	}); err != nil {
		t.Fatal(err)
	}
	finishedAt := startedAt.Add(time.Minute)
	if err := store.FailRelationSync(context.Background(), repository.RelationSyncRun{
		RunID: "skipped", TradeDate: tradeDate,
		Status: repository.RunSkipped, FinishedAt: &finishedAt,
	}); err != nil {
		t.Fatal(err)
	}
	payload := getRelationJSON(t, server, "/api/v1/relations/changes?trade_date="+tradeDate)
	meta := payload["meta"].(map[string]any)
	if meta["sync_status"] != "no_run" || meta["data_status"] != "unknown" {
		t.Fatalf("skipped run escaped the declared status enum: %v", meta)
	}
}
