package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
)

func TestKlineQualityRetainsSourceSharesAndCorrectionEvidence(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	zone := time.FixedZone("Asia/Shanghai", 8*3600)
	date := "2026-11-13"
	at := time.Date(2026, 11, 13, 15, 0, 0, 0, zone)
	stock := graymarket.RankRecord{Code: "000001", Market: 0, RankType: graymarket.RankStock,
		TradeDate: date, SnapshotAt: at, QuoteAvailable: true, OpenPrice: 10, HighPrice: 11,
		LowPrice: 9, ClosePrice: 10, PreviousClose: 10, FetchedAt: at}
	snapshot := graymarket.RankSnapshot{TradeDate: date, RankType: graymarket.RankStock,
		SnapshotAt: at, Records: []graymarket.RankRecord{stock}}
	if err := store.SaveStockArchive(ctx, "funds", snapshot, testMoneyPoints(snapshot)); err != nil {
		t.Fatal(err)
	}
	points := testStockKlines(date, zone, stock)
	for index := range points {
		shares := int64(250)
		points[index].Source = graymarket.KlineSourceTHSFiveMinute
		points[index].ParserVersion = graymarket.KlineParserVersion
		points[index].ValidationStatus = graymarket.KlineDailyVerified
		points[index].SourceVolumeShares = &shares
	}
	if err := store.SaveStockKlines(ctx, "minutes", points); err != nil {
		t.Fatal(err)
	}
	quality, err := store.StockKlineQuality(ctx, date, stock.Code)
	if err != nil || len(quality) != 1 {
		t.Fatalf("quality missing: %+v %v", quality, err)
	}
	if quality[0].ValidationStatus != graymarket.KlineDailyVerified || len(quality[0].SourceVolumeShares) != 48 ||
		quality[0].SourceVolumeShares[0] == nil || *quality[0].SourceVolumeShares[0] != 250 ||
		quality[0].VolumeBasis != "rounded_cumulative_minute_shares" {
		t.Fatalf("source evidence lost: %+v", quality[0])
	}
	// Replacing a provider replaces that provider's evidence atomically.
	for index := range points {
		points[index].Source = graymarket.KlineSourceFiveMinute
		points[index].SourceVolumeShares = nil
		points[index].ValidationStatus = graymarket.KlineDailyCorrected
	}
	points[0].Corrections = []graymarket.KlineCorrection{{SnapshotAt: points[0].SnapshotAt,
		Reason: "zero_volume_opening_auction", Evidence: "minute_and_daily",
		Original: graymarket.KlineValues{OpenPrice: 9.9}, Corrected: graymarket.KlineValues{OpenPrice: 10}}}
	if err := store.SaveStockKlines(ctx, "replacement", points); err != nil {
		t.Fatal(err)
	}
	quality, err = store.StockKlineQuality(ctx, date, stock.Code)
	if err != nil || len(quality[0].Corrections) != 1 || quality[0].Corrections[0].Original.OpenPrice != 9.9 ||
		quality[0].SourceVolumeShares[0] != nil {
		t.Fatalf("replacement evidence invalid: %+v %v", quality, err)
	}
	// Older archives have no recoverable raw correction evidence. Do not
	// retroactively stamp them as checked just because their row count is 48.
	if _, err := store.db.Exec(`DELETE FROM stock_kline_quality WHERE trade_date=?`, date); err != nil {
		t.Fatal(err)
	}
	quality, err = store.StockKlineQuality(ctx, date, stock.Code)
	if err != nil || quality[0].ValidationStatus != graymarket.KlineLegacyUnverified {
		t.Fatalf("legacy evidence should stay unknown: %+v %v", quality, err)
	}
}
