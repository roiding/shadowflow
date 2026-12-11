package api

import (
	"context"
	"net/http"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
)

// relationFreshness states how the stored relation snapshot relates to the
// requested as-of date. "current" means the latest successful observation up
// to as_of was made on as_of itself; "stale" means it predates as_of, so the
// response is carried forward and may miss changes; "no_data" means no sync
// has succeeded by as_of.
type relationSyncStatus struct {
	LastSuccess *repository.RelationSyncRun    `json:"last_success,omitempty"`
	LastRun     *repository.RelationSyncRun    `json:"last_run,omitempty"`
	RecentRuns  []repository.RelationSyncRun   `json:"recent_runs"`
	Checkpoint  *repository.RelationCheckpoint `json:"checkpoint,omitempty"`
}

type relationFailureInfo struct {
	TradeDate    string     `json:"trade_date"`
	ErrorCode    string     `json:"error_code"`
	ErrorMessage string     `json:"error_message"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
}

type relationAttemptInfo struct {
	TradeDate    string               `json:"trade_date"`
	Status       repository.RunStatus `json:"status"`
	ErrorCode    string               `json:"error_code"`
	ErrorMessage string               `json:"error_message"`
	FinishedAt   *time.Time           `json:"finished_at,omitempty"`
}

func relationChangesSyncStatus(hasSuccess bool, lastRun *repository.RelationSyncRun) string {
	if hasSuccess {
		return "success"
	}
	if lastRun == nil {
		return "no_run"
	}
	switch lastRun.Status {
	case repository.RunRunning:
		return "running"
	case repository.RunFailed, repository.RunPartial:
		return "failed"
	case repository.RunSkipped:
		return "no_run"
	default:
		return "no_run"
	}
}

func relationChangesDataStatus(changesCount int, syncStatus string) string {
	if changesCount > 0 {
		return "changes"
	}
	if syncStatus == "success" {
		return "no_changes"
	}
	return "unknown"
}

func relationChangesAttemptInfo(run *repository.RelationSyncRun) *relationAttemptInfo {
	if run == nil {
		return nil
	}
	return &relationAttemptInfo{
		TradeDate: run.TradeDate, Status: run.Status,
		ErrorCode: run.ErrorCode, ErrorMessage: run.ErrorMessage,
		FinishedAt: run.FinishedAt,
	}
}

// RelationFreshnessMeta builds the shared meta fields that mark relation
// payloads with the last successful observation. asOf must already be a
// YYYY-MM-DD string resolved by the caller. Every lookup is a directed
// trade_date<=as_of query, so point-in-time answers never borrow a later
// success and a run storm cannot push the truth out of a scan window.
func (s *Server) RelationFreshnessMeta(ctx context.Context, asOf string) (map[string]any, error) {
	meta := map[string]any{
		"as_of": asOf, "freshness": "no_data",
		"stale_trading_days": nil, "stale_trading_days_available": false,
	}
	lastSuccess, err := s.store.LastSuccessfulRelationSync(ctx, asOf)
	if err != nil {
		return nil, err
	}
	if lastSuccess != nil {
		meta["last_success_trade_date"] = lastSuccess.TradeDate
		meta["last_success_finished_at"] = lastSuccess.FinishedAt
		if lastSuccess.TradeDate == asOf {
			meta["freshness"] = "current"
		} else {
			meta["freshness"] = "stale"
		}
		if staleTradingDays, available := s.relationStaleTradingDays(lastSuccess.TradeDate, asOf); available {
			meta["stale_trading_days"] = staleTradingDays
			meta["stale_trading_days_available"] = true
		}
	}
	lastRun, err := s.store.LastRelationSyncRun(ctx, asOf)
	if err != nil {
		return nil, err
	}
	if lastRun != nil {
		meta["last_run_trade_date"] = lastRun.TradeDate
		meta["last_run_status"] = lastRun.Status
	}
	return meta, nil
}

func (s *Server) boardMembershipMeta(ctx context.Context, asOf string, boardType graymarket.BoardType, boardCode string) (map[string]any, error) {
	meta, err := s.RelationFreshnessMeta(ctx, asOf)
	if err != nil {
		return nil, err
	}
	meta["board_type"], meta["board_code"] = boardType, boardCode
	if graymarket.IsExcludedMembershipBoard(boardType, boardCode, "") {
		meta["membership_excluded"] = true
	}
	return meta, nil
}

func (s *Server) relationStaleTradingDays(lastSuccessDate, asOf string) (int, bool) {
	if s.calendar == nil || !s.calendar.Covers(lastSuccessDate) || !s.calendar.Covers(asOf) {
		return 0, false
	}
	day, err := time.ParseInLocation("2006-01-02", lastSuccessDate, s.location)
	if err != nil {
		return 0, false
	}
	target, err := time.ParseInLocation("2006-01-02", asOf, s.location)
	if err != nil || !day.Before(target) {
		return 0, true
	}
	count := 0
	for day = day.AddDate(0, 0, 1); !day.After(target); day = day.AddDate(0, 0, 1) {
		if !s.calendar.Covers(day.Format("2006-01-02")) {
			return 0, false
		}
		if s.calendar.IsTradingDay(day) {
			count++
		}
	}
	return count, true
}

func (s *Server) relationSyncStatus(w http.ResponseWriter, r *http.Request) {
	asOf, ok := optionalAsOf(w, r, s.location)
	if !ok {
		return
	}
	meta, err := s.RelationFreshnessMeta(r.Context(), asOf)
	if err != nil {
		s.internalError(w, err)
		return
	}
	lastSuccess, err := s.store.LastSuccessfulRelationSync(r.Context(), asOf)
	if err != nil {
		s.internalError(w, err)
		return
	}
	lastRun, err := s.store.LastRelationSyncRun(r.Context(), asOf)
	if err != nil {
		s.internalError(w, err)
		return
	}
	recentRuns, err := s.store.RecentRelationSyncRuns(r.Context(), asOf, 5)
	if err != nil {
		s.internalError(w, err)
		return
	}
	lastFailure, err := s.store.LastFailedRelationSyncRun(r.Context(), asOf)
	if err != nil {
		s.internalError(w, err)
		return
	}
	status := relationSyncStatus{LastSuccess: lastSuccess, LastRun: lastRun, RecentRuns: recentRuns}
	status.Checkpoint, err = s.store.RelationCheckpoint(r.Context(), asOf)
	if err != nil {
		s.internalError(w, err)
		return
	}
	meta["last_failure"] = relationFailure(lastFailure)
	writeJSON(w, http.StatusOK, envelope{Data: status, Meta: meta})
}

func relationFailure(run *repository.RelationSyncRun) *relationFailureInfo {
	if run == nil || run.Status != repository.RunFailed && run.Status != repository.RunPartial {
		return nil
	}
	return &relationFailureInfo{
		TradeDate: run.TradeDate, ErrorCode: run.ErrorCode,
		ErrorMessage: run.ErrorMessage, FinishedAt: run.FinishedAt,
	}
}

// relationChangesWithStatus serves the same change records as the previous
// relationChanges handler but labels them with the sync outcome, so an empty
// list can no longer be confused with a silently failed scan.
func (s *Server) relationChangesWithStatus(w http.ResponseWriter, r *http.Request) {
	tradeDate, ok := dateParam(w, r.URL.Query().Get("trade_date"))
	if !ok {
		return
	}
	var boardType graymarket.BoardType
	if value := r.URL.Query().Get("type"); value != "" {
		boardType, ok = relationBoardTypeParam(w, value)
		if !ok {
			return
		}
	}
	meta, err := s.RelationFreshnessMeta(r.Context(), tradeDate)
	if err != nil {
		s.internalError(w, err)
		return
	}
	hasSuccess, err := s.store.HasSuccessfulRelationSync(r.Context(), tradeDate)
	if err != nil {
		s.internalError(w, err)
		return
	}
	lastRun, err := s.store.LastRelationSyncRunForDate(r.Context(), tradeDate)
	if err != nil {
		s.internalError(w, err)
		return
	}
	lastFailure, err := s.store.LastFailedRelationSyncRunForDate(r.Context(), tradeDate)
	if err != nil {
		s.internalError(w, err)
		return
	}
	// Read state before changes. A publish between these reads can only make a
	// non-empty result conservative; it cannot label a pre-publish empty list
	// as a verified no-change result.
	changes, err := s.store.RelationChanges(r.Context(), tradeDate, boardType)
	if err != nil {
		s.internalError(w, err)
		return
	}
	syncStatus := relationChangesSyncStatus(hasSuccess, lastRun)
	meta["trade_date"] = tradeDate
	meta["board_type"] = boardType
	meta["sync_status"] = syncStatus
	meta["last_attempt"] = relationChangesAttemptInfo(lastRun)
	meta["has_successful_scan"] = hasSuccess
	if failure := relationFailure(lastFailure); failure != nil {
		meta["last_failure"] = failure
	}
	dataStatus := relationChangesDataStatus(len(changes), syncStatus)
	meta["data_status"] = dataStatus
	writeJSON(w, http.StatusOK, envelope{Data: changes, Meta: meta})
}
