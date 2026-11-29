package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

// setTestCalendar attaches an explicit exchange calendar covering the test
// fixtures. Fixture dates are all weekdays and the holiday list is empty, so
// the weekday rule applies exactly as it would with a real annual schedule
// loaded; no test relies on the missing-calendar weekday fallback.
func setTestCalendar(t *testing.T, store *Store) {
	t.Helper()
	calendar, err := tradingcalendar.NewCalendar(nil, nil, "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	store.WithAnalyticsCalendar(calendar)
}

func (store *Store) setDirtyDailyForTest(t *testing.T, snapshot graymarket.RankSnapshot) {
	t.Helper()
	tx, err := store.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := insertRecords(context.Background(), tx, "rank_snapshot", "test-daily",
		snapshot.RequestedDate, string(graymarket.SnapshotDailyClose), snapshot.Records); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO daily_archive_manifest
(trade_date,status,industry_close_rows,industry_money_rows,concept_close_rows,concept_money_rows,
stock_close_rows,stock_money_rows,stock_kline_rows,stock_daily_kline_rows,
expected_stock_rows,expected_stock_kline_rows,code_count,code_set_sha256,
kline_source_counts_json,darktrade_contract,darktradetick_contract,stock_kline_contract,
parser_version,validation_errors_json,updated_at)
VALUES (?,?,0,0,0,0,?,0,0,0,?,0,0,'','{}',?,?,?,?,'[]',?)
`, snapshot.TradeDate, archiveManifestPending,
		len(snapshot.Records), len(snapshot.Records), darkTradeContract,
		darkTradeTickContract, stockKlineContract, archiveParserVersion,
		formatTimestamp(time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE daily_archive_manifest SET updated_at=?
WHERE trade_date=?`, formatTimestamp(time.Now()), snapshot.TradeDate); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
