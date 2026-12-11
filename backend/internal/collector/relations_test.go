package collector

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
	"github.com/roiding/shadowflow/internal/repository/sqlite"
)

type fakeRelationSource struct {
	boards          map[graymarket.BoardType][]graymarket.Board
	constituents    map[string][]graymarket.StockBoardRelation
	catalogErr      error
	errBoardType    graymarket.BoardType
	onConstituents  func()
	constituentErr  map[string]error
	requestedBoards []string
}

func pinRelationNow(testingT *testing.T, at time.Time) {
	testingT.Helper()
	previous := nowRelation
	nowRelation = func() time.Time { return at }
	testingT.Cleanup(func() { nowRelation = previous })
}

func (f *fakeRelationSource) FetchAll(context.Context, graymarket.RankType, string, time.Time) (graymarket.RankSnapshot, error) {
	return graymarket.RankSnapshot{}, errors.New("not used")
}

func (f *fakeRelationSource) FetchBoardCatalog(_ context.Context, boardType graymarket.BoardType) ([]graymarket.Board, error) {
	if f.catalogErr != nil && (f.errBoardType == "" || f.errBoardType == boardType) {
		return nil, f.catalogErr
	}
	return f.boards[boardType], nil
}

func (f *fakeRelationSource) FetchBoardConstituents(_ context.Context, board graymarket.Board) ([]graymarket.StockBoardRelation, error) {
	f.requestedBoards = append(f.requestedBoards, board.Code)
	if f.onConstituents != nil {
		f.onConstituents()
	}
	if err := f.constituentErr[board.Code]; err != nil {
		return nil, err
	}
	return f.constituents[board.Code], nil
}

func TestCollectStockBoardRelationsBuildsBaselineAndChanges(t *testing.T) {
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	source := &fakeRelationSource{
		boards: map[graymarket.BoardType][]graymarket.Board{
			graymarket.BoardIndustry: {{Code: "BK001", Name: "银行", Type: graymarket.BoardIndustry, SourceRank: 1}},
			graymarket.BoardConcept:  {{Code: "BK101", Name: "数字经济", Type: graymarket.BoardConcept, SourceRank: 1}},
		},
		constituents: map[string][]graymarket.StockBoardRelation{
			"BK001": {collectorTestRelation("000001", "BK001", graymarket.BoardIndustry)},
			"BK101": {collectorTestRelation("000001", "BK101", graymarket.BoardConcept)},
		},
	}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.retries = 0
	shanghai := time.FixedZone("Asia/Shanghai", 8*60*60)
	baselineAt := time.Date(2026, 8, 13, 8, 0, 0, 0, shanghai)
	pinRelationNow(t, baselineAt)
	baselineDate := currentTradeDate()
	ctx := context.Background()
	if err := service.CollectStockBoardRelations(ctx, baselineDate); err != nil {
		t.Fatal(err)
	}
	if exists, err := service.HasStockBoardRelations(ctx, baselineDate); err != nil || !exists {
		t.Fatal("successful relation sync was not recorded")
	}
	relations, err := store.StockBoardRelations(ctx, "000001", baselineDate)
	if err != nil || len(relations) != 2 {
		t.Fatalf("baseline was not queryable: records=%+v err=%v", relations, err)
	}
	source.constituents["BK101"] = nil
	changeDate := baselineAt.AddDate(0, 0, 1).Format("2006-01-02")
	pinRelationNow(t, baselineAt.AddDate(0, 0, 1))
	if err := service.CollectStockBoardRelations(ctx, changeDate); err != nil {
		t.Fatal(err)
	}
	changes, err := store.RelationChanges(ctx, changeDate, graymarket.BoardConcept)
	if err != nil || len(changes) != 1 || changes[0].ChangeType != graymarket.RelationRemoved {
		t.Fatalf("removal was not recorded: changes=%+v err=%v", changes, err)
	}
}

func TestCollectStockBoardRelationsDoesNotApplyPartialScan(t *testing.T) {
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	source := &fakeRelationSource{catalogErr: errors.New("upstream unavailable")}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.retries = 0
	pinRelationNow(t, time.Date(2026, 8, 14, 8, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*60*60)))
	err = service.CollectStockBoardRelations(context.Background(), currentTradeDate())
	if err == nil {
		t.Fatal("expected relation sync failure")
	}
	if exists, err := service.HasStockBoardRelations(context.Background(), "2026-08-14"); err != nil || exists {
		t.Fatal("failed relation sync was marked successful")
	}
}

func TestCollectStockBoardRelationsSkipsScreeningConcepts(testingT *testing.T) {
	store, err := sqlite.Open(":memory:")
	if err != nil {
		testingT.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	pinRelationNow(testingT, time.Date(2026, 12, 11, 8, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*60*60)))
	tradeDate := currentTradeDate()
	source := &fakeRelationSource{
		boards: map[graymarket.BoardType][]graymarket.Board{
			graymarket.BoardIndustry: {{Code: "BK0448", Name: "通信设备", Type: graymarket.BoardIndustry}},
			graymarket.BoardConcept: {
				{Code: "BK1633", Name: "昨日高振幅", Type: graymarket.BoardConcept},
				{Code: "BK1128", Name: "CPO概念", Type: graymarket.BoardConcept},
				{Code: "BK9998", Name: "2027年三季报预增", Type: graymarket.BoardConcept},
			},
		},
		constituents: map[string][]graymarket.StockBoardRelation{
			"BK0448": {collectorTestRelation("000001", "BK0448", graymarket.BoardIndustry)},
			"BK1128": {collectorTestRelation("000001", "BK1128", graymarket.BoardConcept)},
		},
		constituentErr: map[string]error{
			"BK1633": errors.New("screening constituents unavailable"),
			"BK9998": errors.New("report screening constituents unavailable"),
		},
		onConstituents: func() {
			checkpoint, err := store.RelationCheckpoint(ctx, tradeDate)
			if err != nil || checkpoint == nil || checkpoint.TotalBoards != 2 {
				testingT.Fatalf("expected only industry and structural concept in checkpoint: checkpoint=%+v err=%v", checkpoint, err)
			}
		},
	}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.relationReadGap = 0
	if err := service.CollectStockBoardRelations(ctx, tradeDate); err != nil {
		testingT.Fatalf("screening concepts blocked the structural relation scan: %v", err)
	}
	wantCodes := []string{"BK0448", "BK1128"}
	if !slices.Equal(source.requestedBoards, wantCodes) {
		testingT.Fatalf("unexpected constituent requests: got %v, want %v", source.requestedBoards, wantCodes)
	}
	relations, err := store.StockBoardRelations(ctx, "000001", tradeDate)
	if err != nil || len(relations) != len(wantCodes) {
		testingT.Fatalf("expected only structural relations: records=%+v err=%v", relations, err)
	}
	for _, code := range wantCodes {
		if !slices.ContainsFunc(relations, func(relation graymarket.StockBoardRelation) bool { return relation.BoardCode == code }) {
			testingT.Fatalf("structural board %s missing from published relations: %v", code, relations)
		}
	}
}

func TestCollectStockBoardRelationsRejectsEmptyStructuralConceptCatalog(testingT *testing.T) {
	for _, testCase := range []struct {
		name     string
		concepts []graymarket.Board
	}{
		{name: "empty"},
		{name: "fully excluded", concepts: []graymarket.Board{{Code: "BK1633", Name: "昨日高振幅", Type: graymarket.BoardConcept}}},
	} {
		testingT.Run(testCase.name, func(test *testing.T) {
			store, err := sqlite.Open(":memory:")
			if err != nil {
				test.Fatal(err)
			}
			defer store.Close()
			ctx := context.Background()
			pinRelationNow(test, time.Date(2026, 12, 11, 8, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*60*60)))
			tradeDate := currentTradeDate()
			source := &fakeRelationSource{
				boards: map[graymarket.BoardType][]graymarket.Board{
					graymarket.BoardIndustry: {{Code: "BK0448", Name: "通信设备", Type: graymarket.BoardIndustry}},
					graymarket.BoardConcept:  testCase.concepts,
				},
				constituents: map[string][]graymarket.StockBoardRelation{
					"BK0448": {collectorTestRelation("000001", "BK0448", graymarket.BoardIndustry)},
				},
			}
			service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err := service.CollectStockBoardRelations(ctx, tradeDate); !errors.Is(err, repository.ErrRelationScanRejected) {
				test.Fatalf("expected catalog rejection, got %v", err)
			}
			if len(source.requestedBoards) != 0 {
				test.Fatalf("incomplete catalog started constituent requests: %v", source.requestedBoards)
			}
			if checkpoint, err := store.RelationCheckpoint(ctx, tradeDate); err != nil || checkpoint != nil {
				test.Fatalf("incomplete catalog started checkpoint: checkpoint=%+v err=%v", checkpoint, err)
			}
			if exists, err := service.HasStockBoardRelations(ctx, tradeDate); err != nil || exists {
				test.Fatalf("incomplete catalog published a scan: exists=%v err=%v", exists, err)
			}
		})
	}
}

func TestConceptCatalogFailurePreservesRelationsAfterIndustryWasStaged(t *testing.T) {
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	source := &fakeRelationSource{
		boards: map[graymarket.BoardType][]graymarket.Board{
			graymarket.BoardIndustry: {{Code: "BK001", Type: graymarket.BoardIndustry}},
			graymarket.BoardConcept:  {{Code: "BK101", Type: graymarket.BoardConcept}},
		},
		constituents: map[string][]graymarket.StockBoardRelation{
			"BK001": {collectorTestRelation("000001", "BK001", graymarket.BoardIndustry)},
			"BK101": {collectorTestRelation("000001", "BK101", graymarket.BoardConcept)},
		},
	}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.retries = 0
	ctx := context.Background()
	shanghai := time.FixedZone("Asia/Shanghai", 8*60*60)
	pinRelationNow(t, time.Date(2026, 9, 7, 8, 0, 0, 0, shanghai))
	tradeDate := currentTradeDate()
	nextDate := time.Date(2026, 9, 8, 8, 0, 0, 0, shanghai).Format("2006-01-02")
	if err := service.CollectStockBoardRelations(ctx, tradeDate); err != nil {
		t.Fatal(err)
	}
	source.constituents["BK001"] = []graymarket.StockBoardRelation{collectorTestRelation("000002", "BK001", graymarket.BoardIndustry)}
	source.catalogErr = errors.New("duplicate concept board code BK0614")
	source.errBoardType = graymarket.BoardConcept
	pinRelationNow(t, time.Date(2026, 9, 8, 8, 0, 0, 0, shanghai))
	if err := service.CollectStockBoardRelations(ctx, nextDate); !errors.Is(err, source.catalogErr) {
		t.Fatalf("expected concept catalog failure, got %v", err)
	}
	if exists, err := service.HasStockBoardRelations(ctx, nextDate); err != nil || exists {
		t.Fatalf("failed scan was marked successful: exists=%v err=%v", exists, err)
	}
	relations, err := store.StockBoardRelations(ctx, "000001", nextDate)
	if err != nil || len(relations) != 2 {
		t.Fatalf("previous complete relationships were changed: relations=%+v err=%v", relations, err)
	}
	relations, err = store.StockBoardRelations(ctx, "000002", nextDate)
	if err != nil || len(relations) != 0 {
		t.Fatalf("staged industry relationships became visible: relations=%+v err=%v", relations, err)
	}
	for _, boardType := range []graymarket.BoardType{graymarket.BoardIndustry, graymarket.BoardConcept} {
		changes, err := store.RelationChanges(ctx, nextDate, boardType)
		if err != nil || len(changes) != 0 {
			t.Fatalf("failed scan emitted %s relationship changes: changes=%+v err=%v", boardType, changes, err)
		}
	}
}

func TestCollectStockBoardRelationsRejectsPastAndFutureDates(t *testing.T) {
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	source := &fakeRelationSource{
		boards: map[graymarket.BoardType][]graymarket.Board{
			graymarket.BoardIndustry: {{Code: "BK001", Type: graymarket.BoardIndustry}},
			graymarket.BoardConcept:  {{Code: "BK101", Name: "数字经济", Type: graymarket.BoardConcept}},
		},
		constituents: map[string][]graymarket.StockBoardRelation{
			"BK001": {collectorTestRelation("000001", "BK001", graymarket.BoardIndustry)},
			"BK101": {collectorTestRelation("000001", "BK101", graymarket.BoardConcept)},
		},
	}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.retries = 0
	ctx := context.Background()
	pinRelationNow(t, time.Date(2026, 11, 14, 8, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*60*60)))
	today := currentTradeDate()
	pastDate := "2000-01-01"
	if pastDate == today {
		t.Fatal("test fixture collides with the current trade date")
	}
	if err := service.CollectStockBoardRelations(ctx, pastDate); err == nil {
		t.Fatal("historical backfill was accepted")
	}
	if err := service.CollectStockBoardRelations(ctx, "9999-12-31"); err == nil {
		t.Fatal("future trade date was accepted")
	}
	if exists, err := service.HasStockBoardRelations(ctx, today); err != nil || exists {
		t.Fatalf("rejected sync wrote a run record: exists=%v err=%v", exists, err)
	}
	if err := service.CollectStockBoardRelations(ctx, today); err != nil {
		t.Fatalf("current trade date was rejected: err=%v", err)
	}
}

func TestCollectStockBoardRelationsRejectsPublishAcrossShanghaiMidnight(t *testing.T) {
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	shanghai := time.FixedZone("Asia/Shanghai", 8*60*60)
	started := time.Date(2026, 11, 14, 23, 59, 59, 0, shanghai)
	pinRelationNow(t, started)
	source := &fakeRelationSource{
		boards: map[graymarket.BoardType][]graymarket.Board{
			graymarket.BoardIndustry: {{Code: "BK001", Type: graymarket.BoardIndustry}},
			graymarket.BoardConcept:  {{Code: "BK101", Name: "数字经济", Type: graymarket.BoardConcept}},
		},
		constituents: map[string][]graymarket.StockBoardRelation{
			"BK001": {collectorTestRelation("000001", "BK001", graymarket.BoardIndustry)},
			"BK101": {collectorTestRelation("000001", "BK101", graymarket.BoardConcept)},
		},
	}
	source.onConstituents = func() {
		nowRelation = func() time.Time { return started.Add(2 * time.Second) }
	}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.retries = 0

	err = service.CollectStockBoardRelations(context.Background(), "2026-11-14")
	if !errors.Is(err, errRelationObservationDateChanged) {
		t.Fatalf("cross-midnight relation scan was not rejected: %v", err)
	}
	if success, queryErr := store.HasSuccessfulRelationSync(context.Background(), "2026-11-14"); queryErr != nil || success {
		t.Fatalf("cross-midnight scan published a snapshot: success=%v err=%v", success, queryErr)
	}
	if relations, queryErr := store.StockBoardRelations(context.Background(), "000001", "2026-11-14"); queryErr != nil || len(relations) != 0 {
		t.Fatalf("cross-midnight membership became visible: relations=%+v err=%v", relations, queryErr)
	}
	lastRun, queryErr := store.LastRelationSyncRunForDate(context.Background(), "2026-11-14")
	if queryErr != nil || lastRun == nil || lastRun.Status != repository.RunFailed ||
		lastRun.ErrorMessage == "" || !strings.Contains(lastRun.ErrorMessage, "completed on 2026-11-15") {
		t.Fatalf("cross-midnight failure was not recorded: run=%+v err=%v", lastRun, queryErr)
	}
}

func collectorTestRelation(stockCode, boardCode string, boardType graymarket.BoardType) graymarket.StockBoardRelation {
	return graymarket.StockBoardRelation{
		StockCode: stockCode, StockName: "stock", BoardCode: boardCode, BoardName: "board", BoardType: boardType,
		RelationSource: graymarket.RelationSourceQuoteClist, RelationScope: graymarket.RelationScopeBoardConstituents,
		DetectedAt: time.Now().UTC(), RawData: `{}`,
	}
}
