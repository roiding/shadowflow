package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/limitup"
)

type recordingQuoteSource struct {
	mu      sync.Mutex
	batches [][]string
	quotes  map[string]limitup.LiveQuote
}

func (source *recordingQuoteSource) ReadLiveQuotes(_ context.Context, codes []string) (map[string]limitup.LiveQuote, error) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.batches = append(source.batches, append([]string(nil), codes...))
	result := make(map[string]limitup.LiveQuote, len(codes))
	for _, code := range codes {
		result[code] = source.quotes[code]
	}
	return result, nil
}

type failingQuoteSource struct {
	calls int
}

func (source *failingQuoteSource) ReadLiveQuotes(context.Context, []string) (map[string]limitup.LiveQuote, error) {
	source.calls++
	return nil, errors.New("upstream EOF")
}

type recordingDarkMoneySource struct {
	calls int
}

func (source *recordingDarkMoneySource) ReadLiveDarkMoney(
	context.Context, string, []string, time.Time,
) (map[string]limitup.LiveDarkMoney, error) {
	source.calls++
	return map[string]limitup.LiveDarkMoney{}, nil
}

func todayRankingNetwork(candidateCount int) limitup.TodayNetwork {
	candidates := make([]limitup.TodayCandidate, 0, candidateCount)
	for index := 0; index < candidateCount; index++ {
		candidates = append(candidates, limitup.TodayCandidate{
			Code:  fmt.Sprintf("%06d", index),
			Name:  fmt.Sprintf("样本%d", index),
			Score: 100 - float64(index),
		})
	}
	return limitup.TodayNetwork{Candidates: candidates, CandidateLimit: 20, ScoreVersion: limitup.TodayScoreVersion}
}

func TestLimitUpTodayNetworkTreatsEmptyArchiveAsAvailableRealtime(t *testing.T) {
	server, store := testServer(t, "")
	t.Cleanup(func() { store.Close() })
	at := time.Date(2026, 11, 6, 10, 42, 0, 0, server.location)
	server.limitUpIntraday = staticIntradaySource{snapshot: limitup.IntradaySnapshot{
		TradeDate: "2026-11-06", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
		FetchedAt: at, TradeStatus: "open", TradeStatusName: "交易中",
		SealedCount: 1,
		Events: []limitup.Event{{
			TradeDate: "2026-11-06", Code: "000001", Name: "实时成员",
			MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed,
		}},
	}}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(
		http.MethodGet, "/api/v1/limit-up/today-network", nil,
	))
	var payload struct {
		Data struct {
			HistoryAvailable bool                     `json:"history_available"`
			Candidates       []limitup.TodayCandidate `json:"candidates"`
			Members          []limitup.TodayMember    `json:"members"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || payload.Data.HistoryAvailable ||
		len(payload.Data.Members) != 1 || len(payload.Data.Candidates) != 0 {
		t.Fatalf("an empty archive must return realtime-only data: %d %s", response.Code, response.Body.String())
	}
}

func TestTodayDisplayQuoteBudgetCoversOnlyTheFinalTopN(t *testing.T) {
	server, store := testServer(t, "")
	t.Cleanup(func() { store.Close() })
	dark := &recordingDarkMoneySource{}
	server.limitUpDarkMoney = dark
	quotes := &recordingQuoteSource{quotes: map[string]limitup.LiveQuote{}}
	server.limitUpQuotes = quotes

	result, status, readCount := server.attachTodayDisplayQuotes(context.Background(), todayRankingNetwork(300))
	if status != "partial" || readCount != 20 {
		t.Fatalf("one batch for the final Top N is the whole budget: status=%s read=%d", status, readCount)
	}
	if len(quotes.batches) != 1 || len(quotes.batches[0]) != 20 {
		t.Fatalf("the quote source must see exactly one final-N batch: %+v", quotes.batches)
	}
	if dark.calls != 0 {
		t.Fatalf("the v2 ranking must never request dark money automatically: %d calls", dark.calls)
	}
	for index, candidate := range result.Candidates {
		if candidate.Code != fmt.Sprintf("%06d", index) {
			t.Fatalf("display quotes must keep the local order: %+v", result.Candidates)
		}
	}
}

func TestTodayDisplayQuoteFailureDegradesWithoutChangingRank(t *testing.T) {
	server, store := testServer(t, "")
	t.Cleanup(func() { store.Close() })
	failing := &failingQuoteSource{}
	server.limitUpQuotes = failing

	base := todayRankingNetwork(30)
	base.CandidateLimit = 30
	result, status, readCount := server.attachTodayDisplayQuotes(context.Background(), base)
	if failing.calls != 1 || status != "failed" || readCount != 30 {
		t.Fatalf("a quote outage must degrade the status, not fail: status=%s read=%d calls=%d",
			status, readCount, failing.calls)
	}
	if len(result.Candidates) != len(base.Candidates) || result.LiveCandidate || !result.LiveUnavailable {
		t.Fatalf("the local ranking must be returned untouched: %+v", result.Candidates)
	}
	for index := range base.Candidates {
		if result.Candidates[index].Code != base.Candidates[index].Code ||
			result.Candidates[index].Score != base.Candidates[index].Score {
			t.Fatalf("a quote outage must not change scores or order: %+v", result.Candidates[index])
		}
	}
}

func TestTodayDisplayQuoteAttachAttachesOnlyRequestedCodes(t *testing.T) {
	server, store := testServer(t, "")
	t.Cleanup(func() { store.Close() })
	now := time.Date(2026, 11, 6, 10, 42, 0, 0, limitup.Shanghai())
	quotes := &recordingQuoteSource{quotes: map[string]limitup.LiveQuote{
		"000000": {
			Code: "000000", Available: true, PreviousClose: 10, HighPrice: 10.4,
			ChangePct: 0.03, TurnoverRate: 0.05, Turnover: 100_000_000,
			FetchedAt: now, ListingDate: "20200101",
		},
	}}
	server.limitUpQuotes = quotes

	result, status, _ := server.attachTodayDisplayQuotes(context.Background(), todayRankingNetwork(5))
	if status != "partial" {
		t.Fatalf("a missing quote must mark the attach as partial: %s", status)
	}
	if !result.Candidates[0].LiveAvailable || result.Candidates[1].LiveAvailable {
		t.Fatalf("only the quoted candidate must be marked live: %+v", result.Candidates)
	}
	if result.QuoteFetchedAt == nil || !result.QuoteFetchedAt.Equal(now) {
		t.Fatalf("the quote timestamp must be attached: %+v", result.QuoteFetchedAt)
	}
}

func TestTodayDisplayQuoteAttachWithoutQuoteSourceOrCandidates(t *testing.T) {
	server, store := testServer(t, "")
	t.Cleanup(func() { store.Close() })
	if _, status, read := server.attachTodayDisplayQuotes(context.Background(), todayRankingNetwork(3)); status != "disabled" || read != 0 {
		t.Fatalf("no quote source must disable the attach: %s %d", status, read)
	}
	server.limitUpQuotes = &recordingQuoteSource{}
	if _, status, read := server.attachTodayDisplayQuotes(context.Background(), limitup.TodayNetwork{}); status != "empty" || read != 0 {
		t.Fatalf("an empty candidate list must skip the quote read: %s %d", status, read)
	}
}
