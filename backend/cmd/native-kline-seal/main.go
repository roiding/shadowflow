// Command native-kline-seal publishes already-materialized native stock
// five-minute archives. It never contacts an upstream supplier.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"
	_ "time/tzdata"

	"github.com/roiding/shadowflow/internal/config"
	"github.com/roiding/shadowflow/internal/repository"
	"github.com/roiding/shadowflow/internal/repository/sqlite"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

const startDate = "2026-08-14"

type result struct {
	TradeDate    string `json:"trade_date"`
	Status       string `json:"status"`
	RevisionID   string `json:"revision_id,omitempty"`
	RevisionNo   int    `json:"revision_no,omitempty"`
	KlineRows    int    `json:"kline_rows,omitempty"`
	ExpectedRows int    `json:"expected_rows,omitempty"`
	Error        string `json:"error,omitempty"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func validateRange(from, to string) (time.Time, time.Time, error) {
	if to == "" {
		return time.Time{}, time.Time{}, errors.New("-to is required")
	}
	day, err := time.Parse("2006-01-02", from)
	if err != nil || day.Format("2006-01-02") != from {
		return time.Time{}, time.Time{}, fmt.Errorf("from must use YYYY-MM-DD")
	}
	through, err := time.Parse("2006-01-02", to)
	if err != nil || through.Format("2006-01-02") != to {
		return time.Time{}, time.Time{}, fmt.Errorf("to must use YYYY-MM-DD")
	}
	if through.Before(day) {
		return time.Time{}, time.Time{}, fmt.Errorf("to must not precede from")
	}
	if from < startDate {
		return time.Time{}, time.Time{}, fmt.Errorf("native history may not start before %s", startDate)
	}
	return day, through, nil
}

func run(args []string) error {
	var from, to string
	flags := flag.NewFlagSet("native-kline-seal", flag.ContinueOnError)
	flags.StringVar(&from, "from", startDate, "inclusive native history start")
	flags.StringVar(&to, "to", "", "inclusive last trade date")
	if err := flags.Parse(args); err != nil {
		return err
	}
	day, through, err := validateRange(from, to)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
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
	output := make([]result, 0, 64)
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	for !day.After(through) {
		currentDay := day
		date := day.Format("2006-01-02")
		day = day.AddDate(0, 0, 1)
		if calendar != nil && !calendar.IsTradingDay(currentDay) {
			continue
		}
		item := seal(context.Background(), store, date)
		output = append(output, item)
		if err := encoder.Encode(item); err != nil {
			return err
		}
	}
	if err := encoder.Encode(map[string]any{"status": "complete", "start": from, "end": to, "dates": output}); err != nil {
		return err
	}
	return nil
}

func seal(ctx context.Context, store *sqlite.Store, date string) result {
	item := result{TradeDate: date}
	if err := store.RefreshArchiveManifestDay(ctx, date); err != nil {
		item.Status, item.Error = "failed", err.Error()
		return item
	}
	manifest, err := store.ArchiveManifest(ctx, date)
	if err == nil && manifest.Status != "complete" {
		err = fmt.Errorf("%w: %s: %v", repository.ErrArchiveIncomplete, date, manifest.ValidationErrors)
	}
	if err != nil {
		if errors.Is(err, repository.ErrArchiveIncomplete) {
			item.Status = "incomplete"
		} else {
			item.Status = "failed"
		}
		item.Error = err.Error()
		return item
	}
	item.KlineRows, item.ExpectedRows = manifest.StockKlineRows, manifest.ExpectedStockKlineRows
	quality, err := store.StockArchiveQuality(ctx, date)
	if err != nil {
		item.Status, item.Error = "failed", err.Error()
		return item
	}
	if quality.KlineRows != quality.ExpectedKlineStocks*quality.ExpectedPoints {
		item.Status, item.Error = "incomplete", "stock kline quality is incomplete"
		return item
	}
	revision, err := store.SealArchiveRevision(ctx, date, "native5m-"+time.Now().UTC().Format("20060102T150405.000000000")+"-"+date)
	if err != nil {
		item.Status, item.Error = "failed", err.Error()
		return item
	}
	item.Status, item.RevisionID, item.RevisionNo = "sealed", revision.RevisionID, revision.RevisionNo
	return item
}
