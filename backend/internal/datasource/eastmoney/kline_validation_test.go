package eastmoney

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
)

func TestHistoricalKlinesValidateNumbersAndDailyOHLC(t *testing.T) {
	for _, tc := range []struct {
		name       string
		field      int
		value      string
		wrongDaily bool
		valid      bool
	}{
		{name: "valid including cents", valid: true},
		{name: "malformed volume", field: 5, value: "not-a-number"},
		{name: "fractional volume", field: 5, value: "1.2"},
		{name: "negative volume", field: 5, value: "-1"},
		{name: "overflow turnover", field: 6, value: "9223372036854775808"},
		{name: "nonfinite close", field: 2, value: "NaN"},
		{name: "nonfinite ratio", field: 10, value: "Inf"},
		{name: "invalid low", field: 4, value: "12"},
		{name: "daily disagreement retains raw candles", wrongDaily: true, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc := time.FixedZone("Asia/Shanghai", 8*3600)
			date := "2026-09-04"
			rows := make([]string, 0, 48)
			for i := range 48 {
				at := researchTimeForIndex(date, i, loc)
				fields := []string{at.Format("2006-01-02 15:04"), "10", "10", "11", "9", "100", "1000.25", "20", "0", "0", "1"}
				if i == 10 && tc.field > 0 {
					fields[tc.field] = tc.value
				}
				rows = append(rows, strings.Join(fields, ","))
			}
			slices.Reverse(rows)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"rc": 0, "data": map[string]any{"klines": rows}})
			}))
			defer server.Close()
			stock := graymarket.RankRecord{Code: "000001", Market: 0, OpenPrice: 10, HighPrice: 11, LowPrice: 9, ClosePrice: 10, PreviousClose: 10, Volume: 999999, Turnover: 999999, SnapshotAt: time.Date(2026, 9, 4, 15, 0, 0, 0, loc)}
			if tc.wrongDaily {
				stock.ClosePrice = 20
			}
			points, err := NewClient("unused", server.Client(), 100).WithStockKlineBaseURL(server.URL).fetchStockKlineFromHistory(context.Background(), date, stock)
			if !tc.valid {
				if err == nil {
					t.Fatal("invalid historical curve was accepted")
				}
				return
			}
			if err != nil || len(points) != 48 {
				t.Fatalf("valid historical curve rejected: %d %v", len(points), err)
			}
			if points[0].SnapshotAt.Format("15:04") != "09:35" || points[47].SnapshotAt.Format("15:04") != "15:00" || points[0].Turnover != 1000 {
				t.Fatalf("unexpected ordered points: %v", points[0])
			}
			if tc.wrongDaily && (points[47].ClosePrice != 10 || points[0].ValidationStatus != graymarket.KlineDailyMismatch) {
				t.Fatal("daily disagreement changed or falsely verified native candles")
			}
		})
	}
}

func TestRangeKlinesValidateRawBarsWithoutClaimingDailyAgreement(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutate    func([]string) []string
		wantError bool
		wantDays  int
	}{
		{name: "valid unordered bars", wantDays: 1},
		{name: "invalid OHLC", wantError: true, mutate: func(rows []string) []string {
			fields := strings.Split(rows[15], ",")
			fields[4] = "12"
			rows[15] = strings.Join(fields, ",")
			return rows
		}},
		{name: "invalid ratio", wantError: true, mutate: func(rows []string) []string {
			fields := strings.Split(rows[15], ",")
			fields[10] = "-1"
			rows[15] = strings.Join(fields, ",")
			return rows
		}},
		{name: "date outside requested interval", wantError: true, mutate: func(rows []string) []string {
			rows[15] = strings.Replace(rows[15], "2026-09-04", "2026-09-03", 1)
			return rows
		}},
		{name: "incomplete date not published", mutate: func(rows []string) []string { return rows[:47] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc := time.FixedZone("Asia/Shanghai", 8*3600)
			date := time.Date(2026, 9, 4, 0, 0, 0, 0, loc)
			rows := make([]string, 0, 48)
			for i := range 48 {
				at := researchTimeForIndex("2026-09-04", i, loc)
				rows = append(rows, at.Format("2006-01-02 15:04")+",10,10,11,9,100,1000,20,0,0,1")
			}
			if tc.mutate != nil {
				rows = tc.mutate(rows)
			}
			slices.Reverse(rows)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"rc": 0, "data": map[string]any{"klines": rows}})
			}))
			defer server.Close()
			stock := graymarket.RankRecord{Code: "000001", Market: 0, SnapshotAt: date}
			published := 0
			err := NewClient("unused", server.Client(), 100).WithStockKlineBaseURL(server.URL).
				FetchStockKlines5mRange(context.Background(), date, date, stock, 48, func(tradeDate string, points []graymarket.StockKlinePoint) {
					published++
					if tradeDate != "2026-09-04" || len(points) != 48 ||
						points[0].SnapshotAt.Format("15:04") != "09:35" || points[47].SnapshotAt.Format("15:04") != "15:00" {
						t.Fatalf("incorrect publication: %s, %v", tradeDate, points)
					}
					for _, point := range points {
						if point.ValidationStatus != graymarket.KlineDailyUnchecked {
							t.Fatal("range backfill falsely claimed daily validation")
						}
					}
				})
			if (err != nil) != tc.wantError || published != tc.wantDays {
				t.Fatalf("published=%d error=%v; want days=%d error=%v", published, err, tc.wantDays, tc.wantError)
			}
		})
	}
}

func TestHistoricalKlinePreservesNativeOpeningAuctionOpen(t *testing.T) {
	loc := time.FixedZone("Asia/Shanghai", 8*3600)
	date := "2026-11-09"
	rows := make([]string, 0, 48)
	for i := range 48 {
		at := researchTimeForIndex(date, i, loc)
		open := "75.35"
		if i > 0 {
			open = "75.80"
		}
		fields := []string{at.Format("2006-01-02 15:04"), open, "75.16", "76.84", "75.16", "100", "1000", "2", "1", "0.5", "1"}
		rows = append(rows, strings.Join(fields, ","))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"rc": 0, "data": map[string]any{"klines": rows}})
	}))
	defer server.Close()
	stock := graymarket.RankRecord{Code: "301557", Market: 0, OpenPrice: 75.80, HighPrice: 76.84, LowPrice: 75.16, ClosePrice: 75.16, PreviousClose: 75.35, SnapshotAt: time.Date(2026, 11, 9, 15, 0, 0, 0, loc)}
	points, err := NewClient("unused", server.Client(), 100).WithStockKlineBaseURL(server.URL).fetchStockKlineFromHistory(context.Background(), date, stock)
	if err != nil || len(points) != 48 || points[0].OpenPrice != 75.35 || points[0].ValidationStatus != graymarket.KlineDailyMismatch {
		t.Fatalf("native opening candle was changed or falsely verified: %d %v", len(points), err)
	}
}

func TestHistoricalKlineNeverRebuildsFirstBarFromOneMinute(t *testing.T) {
	loc := time.FixedZone("Asia/Shanghai", 8*3600)
	date := "2026-11-09"
	fiveMinuteRows := make([]string, 0, 48)
	for i := range 48 {
		at := researchTimeForIndex(date, i, loc)
		open, closePrice, high, low := "75.50", "75.50", "75.60", "75.16"
		volume, turnover := "100", "1000"
		if i == 0 {
			open, closePrice, high, low = "75.35", "76.23", "76.84", "75.35"
			volume, turnover = "422", "3217824"
		}
		if i == 47 {
			open, closePrice, high, low = "75.50", "75.16", "75.50", "75.16"
		}
		fields := []string{at.Format("2006-01-02 15:04"), open, closePrice, high, low, volume, turnover, "2", "1", "0.5", "1"}
		fiveMinuteRows = append(fiveMinuteRows, strings.Join(fields, ","))
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Get("klt") != "5" {
			t.Error("native archive requested a non-five-minute source")
			http.Error(w, "unexpected period", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"rc": 0, "data": map[string]any{"klines": fiveMinuteRows}})
	}))
	defer server.Close()
	stock := graymarket.RankRecord{Code: "301557", Market: 0, OpenPrice: 75.80, HighPrice: 76.84, LowPrice: 75.16, ClosePrice: 75.16, PreviousClose: 75.35, SnapshotAt: time.Date(2026, 11, 9, 15, 0, 0, 0, loc)}
	points, err := NewClient("unused", server.Client(), 100).WithStockKlineBaseURL(server.URL).fetchStockKlineFromHistory(context.Background(), date, stock)
	if err != nil || len(points) != 48 {
		t.Fatalf("zero-auction curve rejected: %d %v", len(points), err)
	}
	first := points[0]
	if !samePrice(first.OpenPrice, 75.35) || !samePrice(first.LowPrice, 75.35) || !samePrice(first.HighPrice, 76.84) || !samePrice(first.ClosePrice, 76.23) {
		t.Fatalf("raw native first bar was modified: %+v", first)
	}
	if first.Volume != 422 || first.Turnover != 3217824 {
		t.Fatalf("first bar volume or turnover was not rebuilt: %+v", first)
	}
	if requests.Load() != 1 || len(first.Corrections) != 0 || first.ValidationStatus != graymarket.KlineDailyMismatch || first.Amplitude != 0.02 {
		t.Fatalf("native candle was synthesized or falsely verified: requests=%d %+v", requests.Load(), first)
	}
}
