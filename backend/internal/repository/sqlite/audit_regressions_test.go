package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"sort"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/limitup"
)

func TestSaveBoardArchiveBatchAllowsIntradayCleanup(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	zone := time.FixedZone("Asia/Shanghai", 8*3600)
	minuteAt := time.Date(2026, 9, 4, 9, 35, 0, 0, zone)
	closeAt := time.Date(2026, 9, 4, 15, 0, 0, 0, zone)

	intraday := graymarket.RankSnapshot{
		TradeDate: "2026-09-04", SnapshotAt: minuteAt, RankType: graymarket.RankIndustry,
		Records: []graymarket.RankRecord{{
			TradeDate: "2026-09-04", SnapshotAt: minuteAt, FetchedAt: minuteAt,
			RankType: graymarket.RankIndustry, Market: 90, Code: "BK0448", Name: "通信设备", Rank: 1,
			MoneyAvailable: true, DarkMoney: 100,
		}},
		RawPages: []graymarket.RawPage{{Page: 1, ContentEncoding: "utf-8", Body: []byte(`{"ok":true}`), FetchedAt: minuteAt}},
	}
	if err := store.SaveIntraday(ctx, "minute-run", intraday, true); err != nil {
		t.Fatal(err)
	}

	archive := graymarket.RankSnapshot{
		TradeDate: "2026-09-04", SnapshotAt: closeAt, RankType: graymarket.RankIndustry,
		Records: []graymarket.RankRecord{{
			TradeDate: "2026-09-04", SnapshotAt: closeAt, FetchedAt: closeAt,
			RankType: graymarket.RankIndustry, Market: 90, Code: "BK0448", Name: "通信设备", Rank: 1,
			MoneyAvailable: true, DarkMoney: 500,
		}},
	}
	if err := store.SaveBoardArchiveBatch(ctx, "eod-run", archive, testMoneyPoints(archive), true, true); err != nil {
		t.Fatal(err)
	}

	var missingDailyClose string
	if err := store.db.QueryRowContext(ctx, `SELECT missing_daily_close_json FROM research_quality WHERE trade_date='2026-09-04' AND rank_type='industry'`).Scan(&missingDailyClose); err != nil {
		t.Fatal(err)
	}
	if missingDailyClose != "[]" {
		t.Fatalf("expected missing_daily_close_json='[]', got %q", missingDailyClose)
	}
	if err := store.CleanupArchivedIntraday(ctx, "2026-09-05"); err != nil {
		t.Fatal(err)
	}
	var remainingWork, remainingRaw int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM rank_intraday_work WHERE trade_date='2026-09-04'`).Scan(&remainingWork); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM raw_response WHERE snapshot_kind='research_5m'`).Scan(&remainingRaw); err != nil {
		t.Fatal(err)
	}
	if remainingWork != 0 || remainingRaw != 0 {
		t.Fatalf("expected intraday work and research_5m raw rows to be cleaned, got work=%d raw=%d", remainingWork, remainingRaw)
	}
}

func TestDegradedStockArchiveConsistentWithManifestAndMissingKlineCodes(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	zone := time.FixedZone("Asia/Shanghai", 8*3600)
	closeAt := time.Date(2026, 11, 13, 15, 0, 0, 0, zone)

	for _, boardType := range []graymarket.RankType{graymarket.RankIndustry, graymarket.RankConcept} {
		boardSnap := graymarket.RankSnapshot{
			TradeDate: "2026-11-13", SnapshotAt: closeAt, RankType: boardType,
			Records: []graymarket.RankRecord{{
				TradeDate: "2026-11-13", SnapshotAt: closeAt, FetchedAt: closeAt,
				RankType: boardType, Market: 90, Code: "BK0001", Name: "测试板块", Rank: 1, MoneyAvailable: true,
			}},
		}
		if err := store.SaveBoardArchiveBatch(ctx, "board-"+string(boardType), boardSnap, testMoneyPoints(boardSnap), true, true); err != nil {
			t.Fatal(err)
		}
	}

	stockSnap := graymarket.RankSnapshot{
		TradeDate: "2026-11-13", SnapshotAt: closeAt, RankType: graymarket.RankStock,
		Records: []graymarket.RankRecord{
			{TradeDate: "2026-11-13", SnapshotAt: closeAt, FetchedAt: closeAt, RankType: graymarket.RankStock, Market: 0, Code: "000001", Name: "平安银行", Rank: 1, MoneyAvailable: true, QuoteAvailable: false},
			{TradeDate: "2026-11-13", SnapshotAt: closeAt, FetchedAt: closeAt, RankType: graymarket.RankStock, Market: 1, Code: "600000", Name: "浦发银行", Rank: 2, MoneyAvailable: true, QuoteAvailable: false},
		},
	}
	if err := store.SaveStockArchiveBatch(ctx, "degraded-stock", stockSnap, testMoneyPoints(stockSnap), true, true); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.HasStockMoneyArchive(ctx, "2026-11-13"); err != nil || !ok {
		t.Fatalf("expected degraded stock money archive to report complete: ok=%v err=%v", ok, err)
	}
	missing, err := store.MissingStockKlineCodes(ctx, "2026-11-13")
	if err != nil || len(missing) != 0 {
		t.Fatalf("expected 0 missing kline codes on degraded day without daily quotes, got codes=%v err=%v", missing, err)
	}
	manifest, err := store.ArchiveManifest(ctx, "2026-11-13")
	if err != nil || manifest.Status != "complete" {
		t.Fatalf("expected complete funding manifest on degraded quote day, got %+v err=%v", manifest, err)
	}
}

func TestWriteHashedValueAndPercentileSortedMatchReference(t *testing.T) {
	cases := []any{
		nil,
		int64(0), int64(1), int64(-42), int64(math.MaxInt64), int64(math.MinInt64),
		float64(0), math.Copysign(0, -1), float64(1.25), float64(-0.00001), float64(1e6), float64(1e7),
		math.NaN(), math.Inf(1), math.Inf(-1),
		"", "shadowflow",
		[]byte(nil), []byte("gzip-body"),
	}
	for _, value := range cases {
		expected := sha256.New()
		switch typed := value.(type) {
		case []byte:
			fmt.Fprintf(expected, "b:%d:", len(typed))
			_, _ = expected.Write(typed)
		case string:
			fmt.Fprintf(expected, "s:%d:%s", len(typed), typed)
		default:
			fmt.Fprintf(expected, "%T:%v", value, value)
		}
		actual := sha256.New()
		writeHashedValue(actual, nil, value)
		if !bytes.Equal(expected.Sum(nil), actual.Sum(nil)) {
			t.Fatalf("hash mismatch for %T (%v)", value, value)
		}
	}

	sample := []float64{10, -5, 0, 10, 10, 42.5, -5, 100}
	sorted := append([]float64(nil), sample...)
	sort.Float64s(sorted)
	for _, probe := range []float64{-10, -5, 0, 5, 10, 42.5, 100, 200} {
		want := percentile(probe, sample)
		got := percentileSorted(probe, sorted)
		if math.Abs(want-got) > 1e-12 {
			t.Fatalf("percentileSorted(%v)=%v, want %v", probe, got, want)
		}
	}
}

func TestSameDayRelationRerunPreservesHistoricalSinceDateAndExcludesBSEStats(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()

	baseline := []graymarket.StockBoardRelation{
		testRelation("000001", "平安银行", "BK0475", "银行", graymarket.BoardIndustry, 1),
		{
			StockCode: "920001", StockMarket: 0, StockName: "北交测试",
			BoardCode: "BK0475", BoardName: "银行", BoardType: graymarket.BoardIndustry,
			SourceOrder: 2, RelationSource: "eastmoney_push2", RelationScope: "industry_constituents",
			DetectedAt: time.Now().UTC(), RawData: `{}`,
		},
	}
	applyTestRelationRun(t, store, ctx, "run-day1", "2026-11-10", baseline)

	// First run on 2026-11-12 removes 000001 and adds 000002.
	firstDay2 := []graymarket.StockBoardRelation{
		testRelation("000002", "万科A", "BK0475", "银行", graymarket.BoardIndustry, 1),
	}
	applyTestRelationRun(t, store, ctx, "run-day2-a", "2026-11-12", firstDay2)

	// Second run on 2026-11-12 restores 000001 (with updated name) and drops 000002.
	secondDay2 := []graymarket.StockBoardRelation{
		testRelation("000001", "平安银行新", "BK0475", "银行", graymarket.BoardIndustry, 1),
		baseline[1],
	}
	applyTestRelationRun(t, store, ctx, "run-day2-b", "2026-11-12", secondDay2)

	var sinceDate, stockName string
	if err := store.db.QueryRowContext(ctx, `SELECT since_date,stock_name FROM stock_board_relation_current WHERE stock_code='000001' AND board_code='BK0475'`).Scan(&sinceDate, &stockName); err != nil {
		t.Fatal(err)
	}
	if sinceDate != "2026-11-10" || stockName != "平安银行新" {
		t.Fatalf("expected historical since_date 2026-11-10 and refreshed name, got since=%s name=%s", sinceDate, stockName)
	}

	counts, docs, err := store.CurrentBoardMembershipStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if docs != 1 || counts[limitup.BoardThemeKey("industry", "BK0475")] != 1 {
		t.Fatalf("expected BSE 92xxxx stock excluded from board stats, got docs=%d counts=%v", docs, counts)
	}
}
