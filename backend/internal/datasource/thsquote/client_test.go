package thsquote

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
)

func TestFetchStockQuotesMapsDocumentedFieldsAndBatchesFifty(t *testing.T) {
	relations := make([]graymarket.StockBoardRelation, 0, 50)
	for index := 0; index < 50; index++ {
		relations = append(relations, graymarket.StockBoardRelation{
			StockCode: fmt.Sprintf("%06d", index+1), StockMarket: 0, StockName: fmt.Sprintf("stock-%d", index),
		})
	}
	var batches int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload snapshotRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		batches++
		if len(payload.CodeList) != 1 || payload.CodeList[0].Market != "33" || len(payload.CodeList[0].Codes) != 50 {
			t.Fatalf("unexpected batch: %+v", payload.CodeList)
		}
		quotes := make([]any, 0, 50)
		for _, code := range payload.CodeList[0].Codes {
			quotes = append(quotes, map[string]any{
				"market": "33", "code": code,
				"data_fields": []string{"55", "6", "7", "8", "9", "10", "13", "19", "1968584", "1771976"},
				"value":       [][]any{{"test-stock", 9.8, 10.0, 10.5, 9.7, 10.1, 678, 123400, 2.25, 1.35}},
			})
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"status_code": 0, "status_msg": "ok",
			"data": map[string]any{"quote_data": quotes, "fail_params": nil},
		})
	}))
	defer server.Close()
	client := NewClient(server.URL, server.Client()).WithSnapshotBaseURL(server.URL)
	quotes, err := client.FetchStockQuotes(context.Background(), relations)
	if err != nil {
		t.Fatal(err)
	}
	if batches != 1 || len(quotes) != 50 {
		t.Fatalf("unexpected request/result counts: batches=%d quotes=%d", batches, len(quotes))
	}
	quote := quotes[0]
	if quote.LatestPrice != 10.1 || quote.HighPrice != 10.5 || quote.LowPrice != 9.7 ||
		quote.OpenPrice != 10.0 || quote.PreviousClose != 9.8 || quote.Volume != 7 || quote.Turnover != 123400 {
		t.Fatalf("fields were mapped incorrectly: %+v", quote)
	}
	// THS sends turnover rate as a percent and the project stores a fraction;
	// the volume ratio already shares Eastmoney's scale.
	if quote.TurnoverRate != 0.0225 || !quote.VolumeRatioAvailable || quote.VolumeRatio != 1.35 {
		t.Fatalf("turnover rate or volume ratio was not normalized: %+v", quote)
	}
	if quote.StockName != "test-stock" || !quote.Available || quote.QuoteTime != "" {
		t.Fatalf("unexpected availability/name: %+v", quote)
	}
}

func TestFetchStockQuotesKeepsNullTurnoverRateDistinctFromZero(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload snapshotRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"status_code": 0, "status_msg": "ok",
			"data": map[string]any{"quote_data": []any{map[string]any{
				"market": "33", "code": "000001",
				"data_fields": []string{"55", "6", "7", "8", "9", "10", "13", "19", "1968584", "1771976"},
				"value":       [][]any{{"suspended", 9.8, 0.0, 0.0, 0.0, 0.0, 0, 0, nil, nil}},
			}}, "fail_params": nil},
		})
	}))
	defer server.Close()
	quotes, err := NewClient(server.URL, server.Client()).WithSnapshotBaseURL(server.URL).
		FetchStockQuotes(context.Background(), []graymarket.StockBoardRelation{{StockCode: "000001"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(quotes) != 1 {
		t.Fatalf("unexpected quote count: %d", len(quotes))
	}
	if quotes[0].VolumeRatioAvailable {
		t.Fatalf("null volume ratio must not be reported as available: %+v", quotes[0])
	}
	if quotes[0].TurnoverRate != 0 {
		t.Fatalf("null turnover rate should stay zero: %+v", quotes[0])
	}
}

func TestFetchStockKline5mBuildsOneStockArchiveCurve(t *testing.T) {
	location := time.FixedZone("Asia/Shanghai", 8*60*60)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload klineRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.CodeList) != 1 || payload.CodeList[0].Market != "33" ||
			len(payload.CodeList[0].Codes) != 1 || payload.CodeList[0].Codes[0] != "000001" ||
			payload.TimePeriod != "min_5" || payload.AdjustType != "actual" ||
			payload.EndTime != time.Date(2026, 11, 13, 15, 0, 0, 0, location).UnixMilli() {
			t.Fatalf("unexpected request: %+v", payload)
		}
		values := make([][]any, 0, 48)
		for index := 0; index < 48; index++ {
			at := time.Date(2026, 11, 13, 9, 35, 0, 0, location).Add(time.Duration(index) * 5 * time.Minute)
			if index >= 24 {
				at = time.Date(2026, 11, 13, 13, 5, 0, 0, location).Add(time.Duration(index-24) * 5 * time.Minute)
			}
			values = append(values, []any{at.UnixMilli(), 10.0, 10.1, 9.9, 10.0, 200, 10})
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"status_code": 0, "status_msg": "ok",
			"data": map[string]any{"quote_data": []any{map[string]any{
				"market": "33", "code": "000001",
				"data_fields": []string{"1", "7", "8", "9", "11", "13", "19"},
				"value":       values,
			}}, "fail_params": nil},
		})
	}))
	defer server.Close()
	client := NewClient(server.URL, server.Client()).WithClock(func() time.Time {
		return time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)
	})
	stock := graymarket.RankRecord{
		Code: "000001", Market: 0, TradeDate: "2026-11-13", SnapshotAt: time.Date(2026, 11, 13, 15, 0, 0, 0, location),
		OpenPrice: 10, HighPrice: 10.1, LowPrice: 9.9, ClosePrice: 10, PreviousClose: 9.8, Volume: 96, TurnoverRate: 0.01,
	}
	points, err := client.FetchStockKline5m(context.Background(), stock)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 48 || points[0].SnapshotAt.Format("15:04") != "09:35" || points[47].SnapshotAt.Format("15:04") != "15:00" {
		t.Fatalf("unexpected curve: count=%d first=%s last=%s", len(points), points[0].SnapshotAt, points[47].SnapshotAt)
	}
	if points[0].Volume != 2 || points[0].Turnover != 10 || points[0].Source != graymarket.KlineSourceTHSFiveMinute {
		t.Fatalf("unexpected point mapping: %+v", points[0])
	}
}

func TestFetchStockKline5mRoundsItsOwnMinuteVolume(t *testing.T) {
	location := time.FixedZone("Asia/Shanghai", 8*60*60)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		values := make([][]any, 0, 48)
		for index := 0; index < 48; index++ {
			at := time.Date(2026, 11, 13, 9, 35, 0, 0, location).Add(time.Duration(index) * 5 * time.Minute)
			if index >= 24 {
				at = time.Date(2026, 11, 13, 13, 5, 0, 0, location).Add(time.Duration(index-24) * 5 * time.Minute)
			}
			// Round cumulative minute shares; the daily session can also
			// include after-hours volume that is absent from these 48 bars.
			values = append(values, []any{at.UnixMilli(), 10.0, 10.1, 9.9, 10.0, 250, 10})
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"status_code": 0, "status_msg": "ok",
			"data": map[string]any{"quote_data": []any{map[string]any{
				"market": "33", "code": "000001",
				"data_fields": []string{"1", "7", "8", "9", "11", "13", "19"},
				"value":       values,
			}}, "fail_params": nil},
		})
	}))
	defer server.Close()
	stock := graymarket.RankRecord{
		Code: "000001", TradeDate: "2026-11-13",
		SnapshotAt: time.Date(2026, 11, 13, 15, 0, 0, 0, location),
		OpenPrice:  10, HighPrice: 10.1, LowPrice: 9.9, ClosePrice: 10, PreviousClose: 9.8,
		Volume: 150, TurnoverRate: 0.02,
	}
	points, err := NewClient(server.URL, server.Client()).FetchStockKline5m(context.Background(), stock)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for index, point := range points {
		total += point.Volume
		if point.Volume < 2 || point.Volume > 3 {
			t.Fatalf("bar volume moved outside the rounding range: %d", point.Volume)
		}
		if point.SourceVolumeShares == nil || *point.SourceVolumeShares != 250 ||
			total != lotsFromShares(int64(index+1)*250) {
			t.Fatalf("minute share provenance or cumulative rounding lost: %+v", point)
		}
	}
	if total != 120 {
		t.Fatalf("bar volume sums to %d, want minute shares / 100 = 120", total)
	}
}

func TestTHSRejectsUnmodifiedEndpointConflictsAndInvalidBars(t *testing.T) {
	zone := time.FixedZone("Asia/Shanghai", 28800)
	for _, tc := range []struct {
		name       string
		mutate     func(*klineQuote)
		wantStale  bool
		wantReject bool
	}{
		{"first open conflict", func(q *klineQuote) { q.Value[0][1] = json.RawMessage(`9.7`) }, true, false},
		{"last close conflict", func(q *klineQuote) { q.Value[47][4] = json.RawMessage(`9.6`) }, true, false},
		{"invalid middle OHLC", func(q *klineQuote) { q.Value[20][1] = json.RawMessage(`12`) }, false, true},
		{"wrong market", func(q *klineQuote) { q.Market = "17" }, false, true},
		{"duplicate field", func(q *klineQuote) { q.DataFields = append(q.DataFields, "7") }, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := klineQuote{Code: "000001", Market: "33", DataFields: []string{"1", "7", "8", "9", "11", "13", "19"}}
			for index := 0; index < 48; index++ {
				at := time.Date(2026, 11, 13, 9, 35, 0, 0, zone).Add(time.Duration(index) * 5 * time.Minute)
				if index >= 24 {
					at = time.Date(2026, 11, 13, 13, 5, 0, 0, zone).Add(time.Duration(index-24) * 5 * time.Minute)
				}
				row := make([]json.RawMessage, 7)
				for col, value := range []any{at.UnixMilli(), 10, 11, 9, 10.5, 200, 2000} {
					row[col], _ = json.Marshal(value)
				}
				q.Value = append(q.Value, row)
			}
			stock := graymarket.RankRecord{Code: "000001", Market: 0, TradeDate: "2026-11-13", OpenPrice: 10,
				HighPrice: 11, LowPrice: 9, ClosePrice: 10.5, PreviousClose: 10, Volume: 96, TurnoverRate: 0.01}
			tc.mutate(&q)
			points, err := decodePoints(q, stock, time.Now())
			if tc.wantReject {
				if err == nil || points != nil {
					t.Fatalf("invalid source data was silently accepted: %d %v", len(points), err)
				}
				return
			}
			if err != nil || len(points) != 48 ||
				tc.wantStale && points[0].ValidationStatus != graymarket.KlineDailyMismatch {
				t.Fatalf("native source was not retained with stale-daily evidence: %d %v", len(points), err)
			}
		})
	}
}

func TestMinuteVolumeNormalizationPreservesEmptyBarsAndBounds(t *testing.T) {
	shares := []int64{149, 0, 101, 0}
	points := make([]graymarket.StockKlinePoint, len(shares))
	for index := range points {
		points[index].SourceVolumeShares = &shares[index]
	}
	if err := normalizeMinuteVolumes(points); err != nil {
		t.Fatal(err)
	}
	for index, want := range []int64{1, 0, 2, 0} {
		if points[index].Volume != want {
			t.Fatalf("volume[%d]=%d, want %d", index, points[index].Volume, want)
		}
	}
	if lotsFromShares(math.MaxInt64) <= 0 {
		t.Fatal("overflow in volume conversion")
	}
}

func TestFetchStockKline5mRejectsBatchAndMisalignedDailyBar(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*graymarket.RankRecord, *[]map[string]any)
	}{
		{
			name: "multi stock response",
			mutate: func(_ *graymarket.RankRecord, response *[]map[string]any) {
				(*response)[0]["quote_data"] = []any{map[string]any{"code": "000001"}, map[string]any{"code": "000002"}}
			},
		},
		{
			name:   "daily close conflict",
			mutate: func(stock *graymarket.RankRecord, _ *[]map[string]any) { stock.ClosePrice = 10.2 },
		},
	}
	location := time.FixedZone("Asia/Shanghai", 8*60*60)
	for _, testCase := range tests {
		t.Run(testCase.name, func(testingT *testing.T) {
			stockForTest := graymarket.RankRecord{Code: "000001", TradeDate: "2026-11-13", OpenPrice: 10, HighPrice: 10.1, LowPrice: 9.9, ClosePrice: 10, PreviousClose: 9.8, Volume: 96}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				values := make([][]any, 0, 48)
				for index := 0; index < 48; index++ {
					at := time.Date(2026, 11, 13, 9, 35, 0, 0, location).Add(time.Duration(index) * 5 * time.Minute)
					if index >= 24 {
						at = time.Date(2026, 11, 13, 13, 5, 0, 0, location).Add(time.Duration(index-24) * 5 * time.Minute)
					}
					values = append(values, []any{at.UnixMilli(), 10, 10.0, 10.1, 9.9, 10.0, 2, 8, 3})
				}
				payload := []map[string]any{{
					"market": "33", "code": "000001", "data_fields": []string{"1", "7", "8", "9", "11", "13", "19"}, "value": values,
				}}
				response := []map[string]any{{"status_code": 0, "status_msg": "ok", "data": map[string]any{"quote_data": payload}}}
				testCase.mutate(&stockForTest, &response)
				_ = json.NewEncoder(writer).Encode(response[0])
			}))
			defer server.Close()
			stock := stockForTest
			if _, err := NewClient(server.URL, server.Client()).FetchStockKline5m(context.Background(), stock); err == nil {
				t.Fatal("expected malformed response to fail")
			}
		})
	}
}

func TestFetchStockKline5mSkipsOtherDatesBeforeSelecting48Buckets(t *testing.T) {
	location := time.FixedZone("Asia/Shanghai", 8*60*60)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		values := make([][]any, 0, 400)
		for day := 3; day <= 12; day++ {
			at := time.Date(2026, 11, day, 9, 35, 0, 0, location)
			values = append(values, []any{at.UnixMilli(), 10, 10.1, 9.9, 10, 200, 10})
		}
		for index := 0; index < 48; index++ {
			at := time.Date(2026, 11, 13, 9, 35, 0, 0, location).Add(time.Duration(index) * 5 * time.Minute)
			if index >= 24 {
				at = time.Date(2026, 11, 13, 13, 5, 0, 0, location).Add(time.Duration(index-24) * 5 * time.Minute)
			}
			values = append(values, []any{at.UnixMilli(), 10, 10.1, 9.9, 10, 200, 10})
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"status_code": 0, "status_msg": "ok",
			"data": map[string]any{"quote_data": []any{map[string]any{
				"market": "33", "code": "000001",
				"data_fields": []string{"1", "7", "8", "9", "11", "13", "19"},
				"value":       values,
			}}, "fail_params": nil},
		})
	}))
	defer server.Close()
	stock := graymarket.RankRecord{
		Code: "000001", TradeDate: "2026-11-13",
		SnapshotAt: time.Date(2026, 11, 13, 15, 0, 0, 0, location),
		OpenPrice:  10, HighPrice: 10.1, LowPrice: 9.9, ClosePrice: 10, PreviousClose: 9.8, Volume: 96,
	}
	points, err := NewClient(server.URL, server.Client()).FetchStockKline5m(context.Background(), stock)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 48 || points[0].SnapshotAt.Format("2006-01-02 15:04") != "2026-11-13 09:35" ||
		points[47].SnapshotAt.Format("2006-01-02 15:04") != "2026-11-13 15:00" {
		t.Fatalf("other dates leaked into the archive curve: count=%d", len(points))
	}
}

// THS reports volume in shares while Eastmoney reports lots. Storing the raw
// THS figure made one provider exactly 100x the other and inflated the derived
// turnover rate by 100x as well.
func TestLotsFromSharesNormalizesProviderUnits(t *testing.T) {
	cases := []struct {
		shares int64
		want   int64
	}{
		{shares: 0, want: 0},
		{shares: 218943000, want: 2189430},
		{shares: 4503300, want: 45033},
		{shares: 250, want: 3},
		{shares: 149, want: 1},
		{shares: 49, want: 0},
	}
	for _, testCase := range cases {
		if got := lotsFromShares(testCase.shares); got != testCase.want {
			t.Fatalf("lotsFromShares(%d)=%d, want %d", testCase.shares, got, testCase.want)
		}
	}
}

func TestMarketForRecord(t *testing.T) {
	for _, testCase := range []struct {
		market int64
		code   string
		want   string
	}{
		{market: 1, code: "600001", want: "17"},
		{market: 0, code: "000001", want: "33"},
		{market: 0, code: "920001", want: "151"},
	} {
		got, err := marketForRecord(graymarket.RankRecord{Market: testCase.market, Code: testCase.code})
		if err != nil || got != testCase.want {
			t.Fatalf("marketForRecord(%d,%s)=%s,%v", testCase.market, testCase.code, got, err)
		}
	}
}
