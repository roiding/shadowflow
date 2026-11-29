package eastmoney

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
)

type stockKlineResponse struct {
	ReturnCode int `json:"rc"`
	Data       *struct {
		Klines []string `json:"klines"`
	} `json:"data"`
}

type stockKlineResult struct {
	points []graymarket.StockKlinePoint
	err    error
}

func decodeKlineBody(body io.Reader, payload any) error {
	// Consume through EOF before accepting JSON so chunked-body truncation
	// reaches the upstream guard even when it follows a complete JSON value.
	const limit = 2 << 20
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return fmt.Errorf("%w: %v", graymarket.ErrDecode, err)
	}
	if len(data) > limit {
		return fmt.Errorf("%w: kline body exceeds %d bytes", graymarket.ErrDecode, limit)
	}
	if err := json.Unmarshal(data, payload); err != nil {
		return fmt.Errorf("%w: %v", graymarket.ErrDecode, err)
	}
	return nil
}

func (c *Client) FetchStockKlines5m(ctx context.Context, snapshot graymarket.RankSnapshot) ([]graymarket.StockKlinePoint, error) {
	points := make([]graymarket.StockKlinePoint, 0, len(snapshot.Records)*48)
	_, err := c.FetchStockKlines5mIncremental(ctx, snapshot, func(batch []graymarket.StockKlinePoint) error {
		points = append(points, batch...)
		return nil
	})
	if err != nil {
		return points, err
	}
	if len(points) != len(snapshot.Records)*48 {
		return nil, fmt.Errorf("incomplete stock kline archive: expected %d points, got %d", len(snapshot.Records)*48, len(points))
	}
	return points, nil
}

// FetchStockKline5m exposes the per-day, per-stock archive fetch to the
// market-data router. The native five-minute series is the only source here;
// the router owns cross-provider failover.
func (c *Client) FetchStockKline5m(ctx context.Context, stock graymarket.RankRecord) ([]graymarket.StockKlinePoint, error) {
	return c.fetchStockKlineWithFallback(ctx, stock.TradeDate, stock)
}

func (c *Client) FetchStockKlines5mIncremental(ctx context.Context, snapshot graymarket.RankSnapshot, persist func([]graymarket.StockKlinePoint) error) (int, error) {
	if snapshot.RankType != graymarket.RankStock || snapshot.TradeDate == "" || len(snapshot.Records) == 0 {
		return 0, fmt.Errorf("invalid stock kline snapshot")
	}
	if err := c.PrepareUpstreamRequests(ctx, "stock-kline", len(snapshot.Records), min(4, len(snapshot.Records))); err != nil {
		return 0, err
	}
	parentCtx := ctx
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	// Four workers keep the upstream connection pool busy while the shared
	// limiter caps request bursts. Persistence is batched by the collector, so
	// this no longer creates one SQLite write transaction per stock.
	workerCount := min(4, len(snapshot.Records))
	jobs := make(chan graymarket.RankRecord, workerCount)
	results := make(chan stockKlineResult, workerCount)
	limiter := time.NewTicker(100 * time.Millisecond)
	defer limiter.Stop()
	var workers sync.WaitGroup
	for range workerCount {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for stock := range jobs {
				select {
				case <-ctx.Done():
					return
				case <-limiter.C:
				}
				points, err := c.fetchStockKlineWithFallback(ctx, snapshot.TradeDate, stock)
				select {
				case results <- stockKlineResult{points: points, err: err}:
				case <-ctx.Done():
					// Watch the cancellable child context, not parentCtx: when the
					// consumer aborts on a persist error it stops draining results
					// and cancels ctx; blocking on parentCtx here would leak every
					// worker still holding a result.
					return
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, stock := range snapshot.Records {
			select {
			case jobs <- stock:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		workers.Wait()
		close(results)
	}()
	var firstErr error
	failedStocks := 0
	completedStocks := 0
	consecutiveFailures := 0
	const maxConsecutiveFailures = 8
	for result := range results {
		if result.err != nil {
			failedStocks++
			consecutiveFailures++
			if firstErr == nil {
				firstErr = result.err
			}
			if consecutiveFailures >= maxConsecutiveFailures {
				cancel()
			}
		} else {
			consecutiveFailures = 0
			if err := persist(result.points); err != nil {
				cancel()
				return completedStocks, fmt.Errorf("persist stock kline batch: %w", err)
			}
			completedStocks++
		}
	}
	if parentCtx.Err() != nil {
		return completedStocks, parentCtx.Err()
	}
	if firstErr != nil {
		return completedStocks, fmt.Errorf("stock kline batch incomplete: completed %d/%d stocks, failed %d; first error: %w",
			completedStocks, len(snapshot.Records), failedStocks, firstErr)
	}
	if completedStocks != len(snapshot.Records) {
		return completedStocks, fmt.Errorf("incomplete stock kline archive: expected %d stocks, got %d", len(snapshot.Records), completedStocks)
	}
	return completedStocks, nil
}

func (c *Client) fetchStockKlineWithRetry(ctx context.Context, tradeDate string, stock graymarket.RankRecord) ([]graymarket.StockKlinePoint, error) {
	var lastErr error
	for attempt := 1; attempt <= 4; attempt++ {
		points, err := c.fetchStockKlineFromHistory(ctx, tradeDate, stock)
		if err == nil {
			return points, nil
		}
		lastErr = err
		if attempt < 4 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * c.stockKlineRetryGap):
			}
		}
	}
	return nil, fmt.Errorf("fetch %s kline: %w", stock.Code, lastErr)
}

// fetchStockKlineWithFallback only fetches native five-minute candles.
// Daily quote disagreements are recorded without changing any source OHLC.
// Cross-provider failover belongs to the marketdata router.
func (c *Client) fetchStockKlineWithFallback(ctx context.Context, tradeDate string, stock graymarket.RankRecord) ([]graymarket.StockKlinePoint, error) {
	return c.fetchStockKlineWithRetry(ctx, tradeDate, stock)
}

func (c *Client) fetchStockKlineFromHistory(ctx context.Context, tradeDate string, stock graymarket.RankRecord) ([]graymarket.StockKlinePoint, error) {
	dateToken := strings.ReplaceAll(tradeDate, "-", "")
	params := url.Values{
		"secid": {fmt.Sprintf("%d.%s", stock.Market, stock.Code)},
		"klt":   {"5"}, "fqt": {"0"}, "beg": {dateToken}, "end": {dateToken},
		"fields1": {"f1,f2,f3,f4,f5,f6"},
		"fields2": {"f51,f52,f53,f54,f55,f56,f57,f58,f59,f60,f61"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.stockKlineBaseURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Mozilla/5.0 ShadowFlow/0.1")
	request.Header.Set("Referer", "https://quote.eastmoney.com/")
	response, err := c.guard.Do(ctx, request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return nil, fmt.Errorf("upstream returned HTTP %d", response.StatusCode)
	}
	var payload stockKlineResponse
	if err := decodeKlineBody(response.Body, &payload); err != nil {
		return nil, err
	}
	if payload.ReturnCode != 0 || payload.Data == nil || len(payload.Data.Klines) != 48 {
		count := 0
		if payload.Data != nil {
			count = len(payload.Data.Klines)
		}
		return nil, fmt.Errorf("%w: expected 48 historical klines, got %d", graymarket.ErrInstrumentUnavailable, count)
	}
	fetchedAt := time.Now().UTC()
	points := make([]graymarket.StockKlinePoint, 48)
	seen := make(map[int]struct{}, 48)
	for _, raw := range payload.Data.Klines {
		fields, err := csv.NewReader(strings.NewReader(raw)).Read()
		if err != nil || len(fields) != 11 {
			return nil, fmt.Errorf("invalid historical kline row %q", raw)
		}
		at, err := time.ParseInLocation("2006-01-02 15:04", fields[0], snapshotLocation(stock.SnapshotAt))
		if err != nil || at.Format("2006-01-02") != tradeDate {
			return nil, fmt.Errorf("%w: historical kline date mismatch %q", graymarket.ErrInstrumentUnavailable, fields[0])
		}
		index, ok := researchMinuteIndexForSource(at)
		if !ok {
			return nil, fmt.Errorf("%w: unexpected historical kline time %s", graymarket.ErrInstrumentUnavailable, fields[0])
		}
		if _, duplicate := seen[index]; duplicate {
			return nil, fmt.Errorf("%w: duplicate historical kline time %s", graymarket.ErrInstrumentUnavailable, fields[0])
		}
		seen[index] = struct{}{}
		numbers, err := klineNumbers(fields, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
		if err != nil {
			return nil, err
		}
		volume, err := klineAmount(numbers[5], true)
		if err != nil {
			return nil, fmt.Errorf("volume at %s: %w", fields[0], err)
		}
		turnover, err := klineAmount(numbers[6], false)
		if err != nil {
			return nil, fmt.Errorf("turnover at %s: %w", fields[0], err)
		}
		points[index] = graymarket.StockKlinePoint{
			TradeDate: tradeDate, SnapshotAt: at, Market: stock.Market, Code: stock.Code, Source: graymarket.KlineSourceFiveMinute,
			OpenPrice: numbers[1], ClosePrice: numbers[2], HighPrice: numbers[3], LowPrice: numbers[4],
			Volume: volume, Turnover: turnover, Amplitude: numbers[7] / 100, ChangePct: numbers[8] / 100,
			ChangeValue: numbers[9], TurnoverRate: numbers[10] / 100, FetchedAt: fetchedAt,
			ParserVersion: graymarket.KlineParserVersion, ValidationStatus: graymarket.KlineDailyVerified,
		}
	}
	if len(seen) != 48 {
		return nil, fmt.Errorf("%w: historical kline has %d distinct points", graymarket.ErrInstrumentUnavailable, len(seen))
	}
	for _, point := range points {
		if err := validateKlinePoint(point); err != nil {
			return nil, err
		}
	}
	if err := validateKlinePrices(points, stock); err != nil {
		for index := range points {
			points[index].ValidationStatus = graymarket.KlineDailyMismatch
		}
	}
	return points, nil
}

func researchTimeForIndex(tradeDate string, index int, location *time.Location) time.Time {
	minute := 9*60 + 35 + index*5
	if index >= 24 {
		minute = 13*60 + 5 + (index-24)*5
	}
	value, _ := time.ParseInLocation("2006-01-02 15:04", fmt.Sprintf("%s %02d:%02d", tradeDate, minute/60, minute%60), location)
	return value
}

func samePrice(left, right float64) bool { return math.Abs(left-right) <= 0.0001 }
func maxKlinePrice(points []graymarket.StockKlinePoint) float64 {
	result := points[0].HighPrice
	for _, point := range points[1:] {
		result = max(result, point.HighPrice)
	}
	return result
}
func minKlinePrice(points []graymarket.StockKlinePoint) float64 {
	result := points[0].LowPrice
	for _, point := range points[1:] {
		result = min(result, point.LowPrice)
	}
	return result
}

func researchMinuteIndexForSource(value time.Time) (int, bool) {
	minutes := value.Hour()*60 + value.Minute()
	if minutes >= 9*60+35 && minutes <= 11*60+30 && (minutes-(9*60+35))%5 == 0 {
		return (minutes - (9*60 + 35)) / 5, true
	}
	if minutes >= 13*60+5 && minutes <= 15*60 && (minutes-(13*60+5))%5 == 0 {
		return 24 + (minutes-(13*60+5))/5, true
	}
	return 0, false
}

// FetchStockKlines5mRange fetches one stock's 5-minute bars over an inclusive
// date range in a single upstream request and emits them grouped per trade
// date. This is the operator-run backfill path: bars are NOT cross-checked
// against the stock's daily bar (the upstream's own BSE series disagrees with
// its daily bar on auction and after-hours prints), and every point is marked
// with the backfill source. Dates whose 5-minute series is incomplete are
// skipped, so the regular per-day task can retry them later.
func (c *Client) FetchStockKlines5mRange(ctx context.Context, from, to time.Time,
	stock graymarket.RankRecord, maxBars int, emit func(tradeDate string, points []graymarket.StockKlinePoint)) error {
	if maxBars < 48 || maxBars > 3000 {
		return fmt.Errorf("%w: range backfill bar budget out of bounds: %d", graymarket.ErrNoData, maxBars)
	}
	if from.After(to) {
		return fmt.Errorf("range backfill start must not follow end")
	}
	params := url.Values{
		"secid": {fmt.Sprintf("%d.%s", stock.Market, stock.Code)},
		"klt":   {"5"}, "fqt": {"0"},
		"beg": {from.Format("20060102")}, "end": {to.Format("20060102")},
		"lmt":     {strconv.Itoa(maxBars)},
		"fields1": {"f1,f2,f3,f4,f5,f6"},
		"fields2": {"f51,f52,f53,f54,f55,f56,f57,f58,f59,f60,f61"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.stockKlineBaseURL+"?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Mozilla/5.0 ShadowFlow/0.1")
	request.Header.Set("Referer", "https://quote.eastmoney.com/")
	response, err := c.guard.Do(ctx, request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return fmt.Errorf("upstream returned HTTP %d", response.StatusCode)
	}
	var payload stockKlineResponse
	if err := decodeKlineBody(response.Body, &payload); err != nil {
		return err
	}
	if payload.ReturnCode != 0 || payload.Data == nil || len(payload.Data.Klines) == 0 {
		count := 0
		if payload.Data != nil {
			count = len(payload.Data.Klines)
		}
		return fmt.Errorf("%w: range kline response has %d bars", graymarket.ErrNoData, count)
	}
	if len(payload.Data.Klines) > maxBars {
		return fmt.Errorf("range kline response exceeds bar budget: %d > %d", len(payload.Data.Klines), maxBars)
	}
	fetchedAt := time.Now().UTC()
	type dayBatch struct {
		points []graymarket.StockKlinePoint
		seen   map[int]struct{}
	}
	days := map[string]*dayBatch{}
	var order []string
	for _, raw := range payload.Data.Klines {
		fields, err := csv.NewReader(strings.NewReader(raw)).Read()
		if err != nil || len(fields) != 11 {
			return fmt.Errorf("invalid historical kline row %q", raw)
		}
		at, err := time.ParseInLocation("2006-01-02 15:04", fields[0], snapshotLocation(stock.SnapshotAt))
		if err != nil {
			return fmt.Errorf("invalid historical kline time %q", fields[0])
		}
		tradeDate := at.Format("2006-01-02")
		if tradeDate < from.Format("2006-01-02") || tradeDate > to.Format("2006-01-02") {
			return fmt.Errorf("range kline date %s is outside requested interval", tradeDate)
		}
		index, ok := researchMinuteIndexForSource(at)
		if !ok {
			return fmt.Errorf("unexpected historical kline time %s", fields[0])
		}
		batch := days[tradeDate]
		if batch == nil {
			batch = &dayBatch{points: make([]graymarket.StockKlinePoint, 48), seen: make(map[int]struct{}, 48)}
			days[tradeDate] = batch
			order = append(order, tradeDate)
		}
		if _, duplicate := batch.seen[index]; duplicate {
			return fmt.Errorf("duplicate historical kline time %s", fields[0])
		}
		batch.seen[index] = struct{}{}
		numbers, err := klineNumbers(fields, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
		if err != nil {
			return err
		}
		volume, err := klineAmount(numbers[5], true)
		if err != nil {
			return fmt.Errorf("volume at %s: %w", fields[0], err)
		}
		turnover, err := klineAmount(numbers[6], false)
		if err != nil {
			return fmt.Errorf("turnover at %s: %w", fields[0], err)
		}
		point := graymarket.StockKlinePoint{
			TradeDate: tradeDate, SnapshotAt: at, Market: stock.Market, Code: stock.Code,
			Source:    graymarket.KlineSourceFiveMinuteBackfill,
			OpenPrice: numbers[1], ClosePrice: numbers[2], HighPrice: numbers[3], LowPrice: numbers[4],
			Volume: volume, Turnover: turnover, Amplitude: numbers[7] / 100, ChangePct: numbers[8] / 100,
			ChangeValue: numbers[9], TurnoverRate: numbers[10] / 100, FetchedAt: fetchedAt,
			ParserVersion: graymarket.KlineParserVersion, ValidationStatus: graymarket.KlineDailyUnchecked,
		}
		// Range backfills may lack a comparable daily session, but each raw
		// candle must still satisfy the price, unit and ratio contract.
		if err := validateKlinePoint(point); err != nil {
			return err
		}
		batch.points[index] = point
	}
	for _, tradeDate := range order {
		batch := days[tradeDate]
		if len(batch.seen) != 48 {
			continue
		}
		emit(tradeDate, batch.points)
	}
	return nil
}
