package collector

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/limitup"
	"github.com/roiding/shadowflow/internal/repository"
)

var errRelationObservationDateChanged = errors.New("live relation observation crossed the Shanghai date boundary")

func currentTradeDate() string {
	return nowRelation().In(limitup.Shanghai()).Format("2006-01-02")
}

func (s *Service) CollectStockBoardRelations(ctx context.Context, requestedTradeDate string) error {
	if _, err := time.Parse("2006-01-02", requestedTradeDate); err != nil {
		return fmt.Errorf("trade date must use YYYY-MM-DD: %w", err)
	}
	// The constituents endpoint is a live snapshot: it only describes the
	// current membership. Writing it under a past date would fabricate
	// history, and a future date has no supplier data at all, so both are
	// rejected before any stage table is touched. The observation date always
	// comes from the pinned clock, never from a scheduler's stale trade date.
	tradeDate := currentTradeDate()
	if requestedTradeDate != tradeDate {
		return fmt.Errorf("live relation observation date is %s, requested %s; historical and future live snapshots are not supported", tradeDate, requestedTradeDate)
	}
	if s.relationSource == nil || s.relationStore == nil {
		return errors.New("stock-board relation synchronization is not configured")
	}
	runID := newRunID()
	startedAt := time.Now().UTC()
	run := repository.RelationSyncRun{RunID: runID, TradeDate: tradeDate, Status: repository.RunRunning, StartedAt: startedAt}
	if err := s.relationStore.StartRelationSync(ctx, run); err != nil {
		return fmt.Errorf("start relation sync: %w", err)
	}

	fail := func(syncErr error) error {
		if currentTradeDate() != tradeDate {
			if err := s.relationStore.ClearRelationCheckpoint(context.WithoutCancel(ctx), runID, tradeDate); err != nil {
				syncErr = errors.Join(syncErr, fmt.Errorf("discard crossed-date checkpoint: %w", err))
			}
		}
		finishedAt := time.Now().UTC()
		run.Status = repository.RunFailed
		run.FinishedAt = &finishedAt
		run.DurationMS = finishedAt.Sub(startedAt).Milliseconds()
		run.ErrorCode = errorCode(syncErr)
		run.ErrorMessage = syncErr.Error()
		if err := s.relationStore.FailRelationSync(context.WithoutCancel(ctx), run); err != nil {
			syncErr = errors.Join(syncErr, fmt.Errorf("finish relation sync: %w", err))
		}
		return syncErr
	}

	if err := s.PrepareUpstreamRequests(ctx, "relations", -1, 1); err != nil {
		return fail(err)
	}
	// Resolve both complete catalogs first. A concept catalog failure must
	// not cause unnecessary constituent requests for the industry catalog.
	seenBoards := make(map[string]graymarket.BoardType, 1024)
	catalog := make([]graymarket.Board, 0, 1024)
	excludedBoards := 0
	for _, boardType := range []graymarket.BoardType{graymarket.BoardIndustry, graymarket.BoardConcept} {
		boards, err := s.fetchBoardCatalog(ctx, boardType)
		if err != nil {
			return fail(err)
		}
		retainedBefore := len(catalog)
		for _, board := range boards {
			if previous, duplicate := seenBoards[board.Code]; duplicate {
				return fail(fmt.Errorf("board code %s appears in both %s and %s catalogs", board.Code, previous, board.Type))
			}
			seenBoards[board.Code] = board.Type
			if graymarket.IsExcludedMembershipBoard(board.Type, board.Code, board.Name) {
				excludedBoards++
				continue
			}
			catalog = append(catalog, board)
		}
		if len(catalog) == retainedBefore {
			return fail(fmt.Errorf("%w: no structural %s boards in relation catalog", repository.ErrRelationScanRejected, boardType))
		}
	}
	s.logger.Info("stock-board membership catalog filtered", "trade_date", tradeDate,
		"structural_boards", len(catalog), "excluded_boards", excludedBoards)
	if currentTradeDate() != tradeDate {
		return fail(fmt.Errorf("%w: expected %s after reading catalogs", errRelationObservationDateChanged, tradeDate))
	}
	completed, err := s.relationStore.PrepareRelationCheckpoint(ctx, runID, tradeDate, catalog)
	if err != nil {
		return fail(fmt.Errorf("prepare relation checkpoint: %w", err))
	}
	for _, count := range completed {
		run.BoardCount++
		run.RelationCount += count
	}
	s.logger.Info("stock-board relation checkpoint resumed", "run_id", runID, "trade_date", tradeDate,
		"completed_boards", run.BoardCount, "total_boards", len(catalog), "relations", run.RelationCount)
	fetchedBoards := 0
	for _, board := range catalog {
		if _, done := completed[string(board.Type)+":"+board.Code]; done {
			continue
		}
		if currentTradeDate() != tradeDate {
			return fail(fmt.Errorf("%w: expected %s before reading %s", errRelationObservationDateChanged, tradeDate, board.Code))
		}
		if fetchedBoards > 0 && s.relationReadGap > 0 && !waitForRetry(ctx, s.relationReadGap) {
			return fail(ctx.Err())
		}
		fetchedBoards++
		relations, err := s.fetchBoardConstituents(ctx, board)
		if err != nil {
			return fail(err)
		}
		observedAt := nowRelation().UTC()
		if observedDate := currentTradeDate(); observedDate != tradeDate {
			return fail(fmt.Errorf("%w: started for %s but completed on %s after reading %s", errRelationObservationDateChanged, tradeDate, observedDate, board.Code))
		}
		if err := s.relationStore.SaveRelationBoardCheckpoint(ctx, runID, tradeDate, board, relations, observedAt); err != nil {
			return fail(fmt.Errorf("checkpoint relations for %s %s: %w", board.Type, board.Code, err))
		}
		run.BoardCount++
		run.RelationCount += len(relations)
		s.logger.Info("stock-board relation board checkpoint saved", "run_id", runID, "trade_date", tradeDate,
			"board_type", board.Type, "board_code", board.Code, "completed_boards", run.BoardCount,
			"total_boards", len(catalog), "relations", len(relations))
	}

	// The supplier data fetched above is a live snapshot. Once the Shanghai
	// date changes, publishing it under the original date would fabricate
	// history by assigning next-day membership to the previous day.
	if observedDate := currentTradeDate(); observedDate != tradeDate {
		return fail(fmt.Errorf("%w: started for %s but completed on %s", errRelationObservationDateChanged, tradeDate, observedDate))
	}
	if err := s.relationStore.StageRelationCheckpoint(ctx, runID, tradeDate); err != nil {
		return fail(fmt.Errorf("stage complete relation checkpoint: %w", err))
	}
	result, err := s.relationStore.ApplyRelationScan(ctx, runID, tradeDate, startedAt)
	if err != nil {
		if errors.Is(err, repository.ErrRelationScanRejected) {
			if clearErr := s.relationStore.ClearRelationCheckpoint(context.WithoutCancel(ctx), runID, tradeDate); clearErr != nil {
				err = errors.Join(err, clearErr)
			}
		}
		return fail(fmt.Errorf("apply relation scan: %w", err))
	}
	run.RelationCount = result.RelationCount
	run.AddedCount = result.AddedCount
	run.RemovedCount = result.RemovedCount
	run.BaselineBuilt = result.BaselineBuilt
	s.logger.Info("stock-board relation sync finished", "run_id", runID, "trade_date", tradeDate,
		"boards", run.BoardCount, "relations", run.RelationCount, "added", run.AddedCount,
		"removed", run.RemovedCount, "baseline_built", run.BaselineBuilt)
	return nil
}

func (s *Service) HasStockBoardRelations(ctx context.Context, tradeDate string) (bool, error) {
	if s.relationStore == nil {
		return false, nil
	}
	return s.relationStore.HasSuccessfulRelationSync(ctx, tradeDate)
}

func (s *Service) fetchBoardCatalog(ctx context.Context, boardType graymarket.BoardType) ([]graymarket.Board, error) {
	// The adapter already handles its transport fallbacks. On a failed
	// catalog/board read, stop this attempt and let the persistent scheduler
	// retry after its cooldown instead of repeating the scan immediately.
	boards, err := s.relationSource.FetchBoardCatalog(ctx, boardType)
	if err != nil {
		return nil, fmt.Errorf("fetch %s board catalog: %w", boardType, err)
	}
	return boards, nil
}

func (s *Service) fetchBoardConstituents(ctx context.Context, board graymarket.Board) ([]graymarket.StockBoardRelation, error) {
	relations, err := s.relationSource.FetchBoardConstituents(ctx, board)
	if err != nil {
		return nil, fmt.Errorf("fetch constituents for %s %s: %w", board.Type, board.Code, err)
	}
	return relations, nil
}

func waitForRetry(ctx context.Context, duration time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(duration):
		return true
	}
}
