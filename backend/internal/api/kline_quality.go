package api

import (
	"context"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository/sqlite"
)

type klineQualityReader interface {
	StockKlineQuality(context.Context, string, string) ([]sqlite.KlineQuality, error)
}

type stockResearchBundleReader interface {
	StockResearchWithQuality(context.Context, string, string, string) (sqlite.StockResearchBundle, error)
}

func (s *Server) readStockResearchBundle(ctx context.Context, tradeDate, code, revisionID string) (sqlite.StockResearchBundle, error) {
	if reader, ok := s.store.(stockResearchBundleReader); ok {
		return reader.StockResearchWithQuality(ctx, tradeDate, code, revisionID)
	}
	var points []graymarket.StockResearchPoint
	var err error
	if revisionID == "" {
		points, err = s.store.StockResearchSeries(ctx, code, tradeDate)
	} else {
		points, err = s.store.StockResearchRevisionSeries(ctx, revisionID, code)
	}
	result := sqlite.StockResearchBundle{TradeDate: tradeDate, Points: points}
	if err != nil {
		return result, err
	}
	if len(points) > 0 {
		result.TradeDate = points[0].TradeDate
	}
	result.Quality, err = s.stockKlineQualityMeta(ctx, result.TradeDate, code)
	return result, err
}

func (s *Server) stockKlineQualityMeta(ctx context.Context, tradeDate, code string) ([]sqlite.KlineQuality, error) {
	reader, ok := s.store.(klineQualityReader)
	if !ok {
		return []sqlite.KlineQuality{}, nil
	}
	return reader.StockKlineQuality(ctx, tradeDate, code)
}
