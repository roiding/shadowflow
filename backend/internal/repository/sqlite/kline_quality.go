package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
)

const stockKlineQualitySchema = `
CREATE TABLE IF NOT EXISTS stock_kline_quality (
  trade_date TEXT NOT NULL,
  market INTEGER NOT NULL,
  code TEXT NOT NULL,
  parser_version TEXT NOT NULL,
  validation_status TEXT NOT NULL,
  source_volume_shares_json TEXT NOT NULL,
  corrections_json TEXT NOT NULL,
  observed_at TEXT NOT NULL,
  PRIMARY KEY (trade_date,market,code),
  FOREIGN KEY (trade_date,market,code) REFERENCES stock_kline_source(trade_date,market,code) ON DELETE CASCADE
) WITHOUT ROWID;
`

// KlineQuality describes the observed source contract, separately from the
// count-only archive completeness flag. Missing legacy evidence stays unknown.
type KlineQuality struct {
	TradeDate          string                       `json:"trade_date"`
	Market             int64                        `json:"market"`
	Code               string                       `json:"code"`
	Source             string                       `json:"source"`
	ParserVersion      string                       `json:"parser_version"`
	ValidationStatus   string                       `json:"validation_status"`
	VolumeUnit         string                       `json:"volume_unit"`
	VolumeBasis        string                       `json:"volume_basis"`
	SourceVolumeShares []*int64                     `json:"source_volume_shares,omitempty"`
	Corrections        []graymarket.KlineCorrection `json:"corrections"`
	ObservedAt         string                       `json:"observed_at"`
}

type StockResearchBundle struct {
	TradeDate string
	Points    []graymarket.StockResearchPoint
	Quality   []KlineQuality
}

// StockResearchWithQuality keeps prices and their provenance on one SQLite
// snapshot, even when a provider replacement commits while the API reads.
func (s *Store) StockResearchWithQuality(ctx context.Context, tradeDate, code, revisionID string) (StockResearchBundle, error) {
	result := StockResearchBundle{TradeDate: tradeDate}
	tx, err := s.readDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	if revisionID != "" {
		result.TradeDate, err = archiveTradeDateByRevision(ctx, tx, revisionID)
		if err != nil {
			return result, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT minute_index,market,code,money_rank,dark_money,regular_money,main_money_inflow,money_available,
open_price_e4,high_price_e4,low_price_e4,close_price_e4,volume,turnover,amplitude_ppm,change_pct_ppm,
change_value_e4,turnover_rate_ppm,kline_available
FROM stock_research_5m WHERE trade_date=? AND code=? ORDER BY minute_index`, result.TradeDate, code)
	if err != nil {
		return result, err
	}
	result.Points, err = scanStockResearchRows(rows, result.TradeDate)
	if err != nil {
		return result, err
	}
	result.Quality, err = readStockKlineQuality(ctx, tx, result.TradeDate, code)
	return result, err
}

func saveKlineQuality(ctx context.Context, tx *sql.Tx, tradeDate string, market int64, code string, points []graymarket.StockKlinePoint, observedAt time.Time) error {
	shares := make([]*int64, 48)
	corrections := make([]graymarket.KlineCorrection, 0)
	version, status := "", ""
	for _, point := range points {
		index, ok := researchMinuteIndex(point.SnapshotAt)
		if !ok {
			return fmt.Errorf("invalid quality minute for %s", code)
		}
		pointStatus := point.ValidationStatus
		if pointStatus == "" {
			pointStatus = graymarket.KlineLegacyUnverified
		}
		if status != "" && (status != pointStatus || version != point.ParserVersion) {
			return fmt.Errorf("mixed kline validation contracts for %s", code)
		}
		version, status = point.ParserVersion, pointStatus
		shares[index] = point.SourceVolumeShares
		corrections = append(corrections, point.Corrections...)
	}
	if version == "" {
		version = archiveParserVersion
	}
	sharesJSON, err := json.Marshal(shares)
	if err != nil {
		return err
	}
	correctionsJSON, err := json.Marshal(corrections)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO stock_kline_quality
(trade_date,market,code,parser_version,validation_status,source_volume_shares_json,corrections_json,observed_at)
VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(trade_date,market,code) DO UPDATE SET
parser_version=excluded.parser_version,validation_status=excluded.validation_status,
source_volume_shares_json=excluded.source_volume_shares_json,corrections_json=excluded.corrections_json,
observed_at=excluded.observed_at`, tradeDate, market, code, version, status,
		string(sharesJSON), string(correctionsJSON), formatTimestamp(observedAt))
	return err
}

func (s *Store) StockKlineQuality(ctx context.Context, tradeDate, code string) ([]KlineQuality, error) {
	return readStockKlineQuality(ctx, s.readDB(), tradeDate, code)
}

func readStockKlineQuality(ctx context.Context, reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, tradeDate, code string) ([]KlineQuality, error) {
	rows, err := reader.QueryContext(ctx, `SELECT source.trade_date,source.market,source.code,source.source,
coalesce(quality.parser_version,source.parser_version),coalesce(quality.validation_status,'legacy_unverified'),
coalesce(quality.source_volume_shares_json,'[]'),coalesce(quality.corrections_json,'[]'),
coalesce(quality.observed_at,source.fetched_at)
FROM stock_kline_source AS source LEFT JOIN stock_kline_quality AS quality
ON quality.trade_date=source.trade_date AND quality.market=source.market AND quality.code=source.code
WHERE source.trade_date=? AND source.code=? ORDER BY source.market`, tradeDate, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]KlineQuality, 0)
	for rows.Next() {
		var item KlineQuality
		var sharesJSON, correctionsJSON string
		if err := rows.Scan(&item.TradeDate, &item.Market, &item.Code, &item.Source, &item.ParserVersion,
			&item.ValidationStatus, &sharesJSON, &correctionsJSON, &item.ObservedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(sharesJSON), &item.SourceVolumeShares); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(correctionsJSON), &item.Corrections); err != nil {
			return nil, err
		}
		item.VolumeUnit, item.VolumeBasis = "lot_100_shares", "supplier_reported"
		if item.ParserVersion == graymarket.KlineParserVersion && item.Source == graymarket.KlineSourceTHSFiveMinute {
			item.VolumeBasis = "rounded_cumulative_minute_shares"
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
