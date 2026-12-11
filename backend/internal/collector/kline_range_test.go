package collector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/datasource/eastmoney"
	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
	"github.com/roiding/shadowflow/internal/repository/sqlite"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

type fakeRangeSource struct {
	calls int
	codes []string
}

func (fake *fakeRangeSource) FetchAll(context.Context, graymarket.RankType, string, time.Time) (graymarket.RankSnapshot, error) {
	return graymarket.RankSnapshot{}, nil
}

func (fake *fakeRangeSource) FetchStockKlines5mRange(ctx context.Context, from, to time.Time,
	stock graymarket.RankRecord, maxBars int, emit func(tradeDate string, points []graymarket.StockKlinePoint)) error {
	fake.calls++
	fake.codes = append(fake.codes, stock.Code)
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		tradeDate := day.Format("2006-01-02")
		points := make([]graymarket.StockKlinePoint, 0, 48)
		for _, session := range []struct{ start, end int }{{9*60 + 35, 11*60 + 30}, {13*60 + 5, 15 * 60}} {
			for minute := session.start; minute <= session.end; minute += 5 {
				at := time.Date(day.Year(), day.Month(), day.Day(), minute/60, minute%60, 0, 0, day.Location())
				points = append(points, graymarket.StockKlinePoint{
					TradeDate: tradeDate, SnapshotAt: at,
					Market: stock.Market, Code: stock.Code,
					Source:    graymarket.KlineSourceFiveMinuteBackfill,
					OpenPrice: 10, ClosePrice: 10, HighPrice: 10, LowPrice: 10,
					FetchedAt: at,
				})
			}
		}
		emit(tradeDate, points)
	}
	return nil
}

func TestCollectStockKlineRangePatchFetchesEachStockOnce(testingT *testing.T) {
	source := &fakeRangeSource{}
	store := &fakeStore{hasDailyClose: true, missingKlines: []string{"300413", "920718"},
		dailyCloseRows: []graymarket.RankRecord{
			{Market: 0, Code: "300413", Name: "甲", QuoteAvailable: true},
			{Market: 0, Code: "920718", Name: "乙", QuoteAvailable: true},
		}}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	report, err := service.CollectStockKlineRangePatch(context.Background(),
		time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC))
	if err != nil {
		testingT.Fatal(err)
	}
	if source.calls != 2 {
		testingT.Fatalf("expected one fetch per stock, got %d calls", source.calls)
	}
	if report.Stocks != 2 || report.RowsWritten != 192 || len(report.IncompleteDates) != 0 {
		testingT.Fatalf("unexpected report: %+v", report)
	}
	if store.savedKlineRows != 192 {
		testingT.Fatalf("expected 192 persisted rows, got %d", store.savedKlineRows)
	}
	if len(store.finished) != 1 || store.finished[0].Status != repository.RunSuccess {
		testingT.Fatalf("range run was not settled as success: %+v", store.finished)
	}
	if len(store.sealedRevisions) != 2 ||
		store.sealedRevisions[0].TradeDate != "2026-11-05" ||
		store.sealedRevisions[1].TradeDate != "2026-11-06" ||
		!strings.HasPrefix(store.sealedRevisions[0].RevisionID, "kline-range-") {
		testingT.Fatalf("expected touched dates resealed, got %+v", store.sealedRevisions)
	}
}

func TestCollectStockKlineRangePatchSkipsErrNoDataAndPropagatesStorageError(t *testing.T) {
	source := &fakeRangeSource{}
	dbLocked := errors.New("sqlite busy")
	store := &fakeStore{
		hasDailyClose:  true,
		missingKlines:  []string{"300413"},
		dailyCloseRows: []graymarket.RankRecord{{Market: 0, Code: "300413", Name: "甲", QuoteAvailable: true}},
		missingKlineErr: map[string]error{
			"2026-11-05": fmt.Errorf("%w: no archive", graymarket.ErrNoData),
			"2026-11-06": dbLocked,
		},
	}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := service.CollectStockKlineRangePatch(context.Background(),
		time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC))
	if !errors.Is(err, dbLocked) {
		t.Fatalf("expected storage error %v, got %v", dbLocked, err)
	}
	if source.calls != 0 {
		t.Fatalf("expected no upstream fetches on storage error, got %d", source.calls)
	}
}

func TestCollectStockKlineRangePatchIgnoresIncompleteSealAndFailsOnSealError(t *testing.T) {
	source := &fakeRangeSource{}
	store := &fakeStore{
		hasDailyClose:  true,
		missingKlines:  []string{"300413"},
		dailyCloseRows: []graymarket.RankRecord{{Market: 0, Code: "300413", Name: "甲", QuoteAvailable: true}},
		sealErr: map[string]error{
			"2026-11-05": repository.ErrArchiveIncomplete,
		},
	}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := service.CollectStockKlineRangePatch(context.Background(),
		time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("expected ErrArchiveIncomplete to be ignored, got %v", err)
	}
	if len(store.sealedRevisions) != 1 || store.sealedRevisions[0].TradeDate != "2026-11-06" {
		t.Fatalf("expected complete date 2026-11-06 resealed, got %+v", store.sealedRevisions)
	}

	sealBoom := errors.New("disk I/O error")
	failStore := &fakeStore{
		hasDailyClose:  true,
		missingKlines:  []string{"300413"},
		dailyCloseRows: []graymarket.RankRecord{{Market: 0, Code: "300413", Name: "甲", QuoteAvailable: true}},
		sealErr:        map[string]error{"2026-11-05": sealBoom},
	}
	failService := New(&fakeRangeSource{}, failStore, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := failService.CollectStockKlineRangePatch(context.Background(),
		time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)); !errors.Is(err, sealBoom) {
		t.Fatalf("expected seal error %v, got %v", sealBoom, err)
	}
	if len(failStore.finished) != 1 || failStore.finished[0].Status != repository.RunFailed {
		t.Fatalf("expected run settled as failed, got %+v", failStore.finished)
	}
}

func TestCollectStockKlineRangePatchResealsCompleteFundingDayInSQLite(t *testing.T) {
	ctx := context.Background()
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	calendar, err := tradingcalendar.NewCalendar(nil, nil, "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	store.WithAnalyticsCalendar(calendar)

	tradeDate := "2026-11-05"
	closeAt := time.Date(2026, 11, 5, 15, 0, 0, 0, shanghaiZone)
	moneyGen := &fakeSource{}

	for _, rankType := range []graymarket.RankType{graymarket.RankIndustry, graymarket.RankConcept} {
		boardSnap := graymarket.RankSnapshot{
			TradeDate: tradeDate, RequestedDate: tradeDate, RankType: rankType, SnapshotAt: closeAt,
			Records: []graymarket.RankRecord{{
				SnapshotAt: closeAt, TradeDate: tradeDate, RankType: rankType, Rank: 1,
				Market: 90, Code: "BK001", Name: string(rankType),
				OpenPrice: 10, HighPrice: 11, LowPrice: 9, ClosePrice: 10, PreviousClose: 9.5,
				QuoteAvailable: true, MoneyAvailable: true, DarkMoney: 100, FetchedAt: closeAt,
			}},
		}
		points, err := moneyGen.FetchMoney5m(ctx, boardSnap, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveBoardArchive(ctx, "board-"+string(rankType), boardSnap, points); err != nil {
			t.Fatal(err)
		}
	}

	stockSnap := graymarket.RankSnapshot{
		TradeDate: tradeDate, RequestedDate: tradeDate, RankType: graymarket.RankStock, SnapshotAt: closeAt,
		Records: []graymarket.RankRecord{{
			SnapshotAt: closeAt, TradeDate: tradeDate, RankType: graymarket.RankStock, Rank: 1,
			Market: 0, Code: "300413", Name: "芒果超媒",
			OpenPrice: 10, HighPrice: 11, LowPrice: 9, ClosePrice: 10, PreviousClose: 9.5,
			Volume: 1000, Turnover: 100000, QuoteAvailable: true, MoneyAvailable: true, DarkMoney: 500, FetchedAt: closeAt,
		}},
	}
	stockMoney, err := moneyGen.FetchMoney5m(ctx, stockSnap, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveStockArchive(ctx, "stock-money", stockSnap, stockMoney); err != nil {
		t.Fatal(err)
	}
	fundingRev, err := store.SealArchiveRevision(ctx, tradeDate, "funding-initial")
	if err != nil {
		t.Fatal(err)
	}
	if fundingRev.RevisionNo != 1 {
		t.Fatalf("expected initial revision 1, got %+v", fundingRev)
	}

	service := New(&fakeRangeSource{}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	day := time.Date(2026, 11, 5, 0, 0, 0, 0, shanghaiZone)
	report, err := service.CollectStockKlineRangePatch(ctx, day, day)
	if err != nil {
		t.Fatal(err)
	}
	if report.RowsWritten != 48 || len(report.IncompleteDates) != 0 {
		t.Fatalf("unexpected range report: %+v", report)
	}

	manifest, err := store.ArchiveManifest(ctx, tradeDate)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Status != "complete" || manifest.RevisionNo != 2 || !strings.HasPrefix(manifest.CurrentRevisionID, "kline-range-") {
		t.Fatalf("expected clean resealed revision 2, got %+v", manifest)
	}
	series, err := store.StockResearchRevisionSeries(ctx, manifest.CurrentRevisionID, "300413")
	if err != nil {
		t.Fatalf("expected resealed revision series readable without ErrRevisionUnavailable, got %v", err)
	}
	if len(series) != 48 || !series[0].KlineAvailable {
		t.Fatalf("expected 48 kline-available points on resealed revision, got len=%d", len(series))
	}
	if features, _, err := store.DailyFeatures(ctx, tradeDate, manifest.CurrentRevisionID, graymarket.RankStock); err != nil || len(features) != 1 {
		t.Fatalf("expected daily features rebuilt for resealed revision, len=%d err=%v", len(features), err)
	}
}

func (s *fakeStore) CountBoardDailyCloseRows(ctx context.Context, tradeDate string) (map[graymarket.RankType]int, error) {
	return map[graymarket.RankType]int{graymarket.RankIndustry: 0, graymarket.RankConcept: 0}, nil
}

func (s *fakeStore) RefreshArchiveManifestDay(ctx context.Context, tradeDate string) error {
	return nil
}

type fakeBoardKlineSource struct {
	calls  int
	boards []string
}

func (fake *fakeBoardKlineSource) FetchBoardCatalog(ctx context.Context, boardType graymarket.BoardType) ([]graymarket.Board, error) {
	return []graymarket.Board{{Code: "BK0433", Name: "农林牧渔", Type: boardType, SourceRank: 0}}, nil
}

func (fake *fakeBoardKlineSource) FetchBoardConstituents(ctx context.Context, board graymarket.Board) ([]graymarket.StockBoardRelation, error) {
	return nil, nil
}

func (fake *fakeBoardKlineSource) FetchBoardDailyKlinesRange(ctx context.Context, from, to time.Time,
	board graymarket.Board, emit func(tradeDate string, bar eastmoney.BoardDailyBar)) error {
	fake.calls++
	fake.boards = append(fake.boards, string(board.Type)+":"+board.Code)
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		tradeDate := day.Format("2006-01-02")
		emit(tradeDate, eastmoney.BoardDailyBar{TradeDate: tradeDate, Open: 10, Close: 11, High: 12, Low: 9,
			Volume: 1000, Amount: 100000, ChangeValue: 1, ChangePct: 10, Amplitude: 30, TurnoverRate: 1})
	}
	return nil
}

type boardSourceAdapter struct {
	*fakeRangeSource
	*fakeBoardKlineSource
}

func TestCollectBoardDailyCloseBackfillFillsMissingDimensions(t *testing.T) {
	store := &fakeStore{hasDailyClose: true, missingKlines: []string{}}
	source := &boardSourceAdapter{fakeRangeSource: &fakeRangeSource{}, fakeBoardKlineSource: &fakeBoardKlineSource{}}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	report, err := service.CollectBoardDailyCloseBackfill(context.Background(),
		time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if source.fakeBoardKlineSource.calls != 2 {
		t.Fatalf("expected two board fetches (industry+concept), got %d", source.fakeBoardKlineSource.calls)
	}
	if report.RowsWritten != 2 || len(report.RemainingGaps) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(store.finished) != 1 || store.finished[0].Status != repository.RunSuccess {
		t.Fatalf("run was not settled as success: %+v", store.finished)
	}
}
