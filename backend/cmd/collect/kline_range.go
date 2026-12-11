package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/roiding/shadowflow/internal/collector"
	"github.com/roiding/shadowflow/internal/config"
	"github.com/roiding/shadowflow/internal/datasource/eastmoney"
	"github.com/roiding/shadowflow/internal/datasource/thsquote"
	"github.com/roiding/shadowflow/internal/datasource/upstream"
	"github.com/roiding/shadowflow/internal/marketdata"
	"github.com/roiding/shadowflow/internal/repository/sqlite"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

// collectStockKlineRange patches every missing 5-minute kline between two
// dates by fetching each stock ONCE for the whole range (operator-run backfill).
func collectStockKlineRange(cfg config.Config, from, to string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Hour)
	defer cancel()
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return err
	}
	fromDate, err := time.ParseInLocation("2006-01-02", from, location)
	if err != nil || fromDate.Format("2006-01-02") != from {
		return fmt.Errorf("from must use YYYY-MM-DD")
	}
	toDate, err := time.ParseInLocation("2006-01-02", to, location)
	if err != nil || toDate.Format("2006-01-02") != to {
		return fmt.Errorf("to must use YYYY-MM-DD")
	}
	store, err := sqlite.OpenWithCold(cfg.DatabasePath, cfg.ColdDatabasePath, cfg.SQLiteReadConns)
	if err != nil {
		return err
	}
	defer store.Close()
	calendar, err := tradingcalendar.Load(cfg.CalendarPath)
	if err != nil {
		return fmt.Errorf("load analytics calendar: %w", err)
	}
	store.WithAnalyticsCalendar(calendar)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	bootstrapCtx, bootstrapCancel := context.WithTimeout(context.Background(), cfg.ProxyPoolRequestTimeout)
	upstreamResult, err := upstream.NewClient(bootstrapCtx, cfg, logger)
	bootstrapCancel()
	if err != nil {
		return err
	}
	if upstreamResult.Pool != nil {
		defer upstreamResult.Pool.Stop()
	}
	client := eastmoney.NewClient(cfg.UpstreamBaseURL, upstreamResult.Client, cfg.PageSize).
		WithQuoteBaseURLs(cfg.QuoteBaseURLs).WithUpstreamGuard(upstreamResult.Guard)
	thsQuoteClient := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	marketProviders, err := marketdata.NewProviderSet(client, thsquote.NewClient("", thsQuoteClient),
		marketdata.Options{Cooldown: cfg.MarketProviderCooldown, Logger: logger})
	if err != nil {
		return err
	}
	service := collector.New(client, store, logger).
		WithAllowMissingQuotes(cfg.AllowMissingQuotes).
		WithStockQuoteSource(marketProviders.DailyCloseQuotes).
		WithBoardQuoteSource(marketProviders.BoardQuotes).
		WithStockKlineSource(marketProviders.Klines).
		WithStockKlineRangeSource(marketProviders.KlineRanges).
		WithUpstreamPreparer(marketProviders)
	report, err := service.CollectStockKlineRangePatch(ctx, fromDate, toDate)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	return nil
}
