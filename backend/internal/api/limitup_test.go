package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/limitup"
	"github.com/roiding/shadowflow/internal/repository"
	"github.com/roiding/shadowflow/internal/repository/sqlite"
	"github.com/roiding/shadowflow/internal/thsfocus"
)

func TestLimitUpAPIsReadIndependentEvents(testingT *testing.T) {
	server, store := testServer(testingT, "")
	defer store.Close()
	server, err := New(store, server.calendar, server.logger, Options{ScanRatePerMinute: 10000})
	if err != nil {
		testingT.Fatal(err)
	}
	empty := httptest.NewRecorder()
	server.Handler().ServeHTTP(empty, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/overview?as_of=2026-08-03", nil))
	if empty.Code != http.StatusOK || !strings.Contains(empty.Body.String(), `"observed_days":0`) || !strings.Contains(empty.Body.String(), `"stocks":[]`) {
		testingT.Fatalf("empty source must not invent data: %d %s", empty.Code, empty.Body.String())
	}
	snapshot := limitup.Snapshot{
		TradeDate: "2026-08-03", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
		FetchedAt:   time.Date(2026, 8, 3, 16, 0, 0, 0, limitup.Shanghai()),
		SealedCount: 2, TouchedCount: 2,
		Events: []limitup.Event{
			{TradeDate: "2026-08-03", Code: "000001", Name: "甲", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
			{TradeDate: "2026-08-03", Code: "000002", Name: "乙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
		},
		RawPages: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
	}
	if err := store.SaveLimitUpSnapshot(context.Background(), snapshot); err != nil {
		testingT.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/stocks/000001?as_of=2026-08-03&min_overlap=1", nil))
	var result struct {
		Data limitup.Analysis `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		testingT.Fatal(err)
	}
	if response.Code != http.StatusOK || result.Data.Profile.TouchDays != 1 || len(result.Data.Links) != 1 ||
		result.Data.Links[0].Code != "000002" || result.Data.Links[0].Phi != nil || result.Data.Events[0].OpenCount != nil {
		testingT.Fatalf("unexpected result without OHLC/relations archives: %d %+v", response.Code, result)
	}
	for target, status := range map[string]int{
		"/api/v1/limit-up/stocks/000003?as_of=2026-08-03":             http.StatusNotFound,
		"/api/v1/limit-up/stocks/000001?as_of=2026-08-02":             http.StatusNotFound,
		"/api/v1/limit-up/stocks/ABC001":                              http.StatusBadRequest,
		"/api/v1/limit-up/overview?days=367":                          http.StatusBadRequest,
		"/api/v1/limit-up/overview?days=0":                            http.StatusBadRequest,
		"/api/v1/limit-up/overview?days=30&days=90":                   http.StatusBadRequest,
		"/api/v1/limit-up/overview?scope=HS":                          http.StatusBadRequest,
		"/api/v1/limit-up/stocks/000001?event=minute":                 http.StatusBadRequest,
		"/api/v1/limit-up/stocks/000001?order=invalid":                http.StatusBadRequest,
		"/api/v1/limit-up/stocks/000001?as_of=2026-08-03&limit=101":   http.StatusBadRequest,
		"/api/v1/limit-up/today-network?days=365&min_overlap=1&top=2": http.StatusBadRequest,
	} {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if response.Code != status {
			testingT.Fatalf("%s: got %d, want %d: %s", target, response.Code, status, response.Body.String())
		}
	}
}

func TestLimitUpAPIsRequireConfiguredToken(testingT *testing.T) {
	server, store := testServer(testingT, "")
	defer store.Close()
	token := "limit-up-research-test-token"
	server, err := New(store, server.calendar, server.logger, Options{APIToken: token})
	if err != nil {
		testingT.Fatal(err)
	}
	for _, path := range []string{"/api/v1/limit-up/overview", "/api/v1/limit-up/stocks/000001", "/api/v1/limit-up/today-network"} {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusUnauthorized {
			testingT.Fatalf("research route must require bearer token: %s got %d", path, response.Code)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/overview", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		testingT.Fatalf("valid token rejected: %d %s", response.Code, response.Body.String())
	}
}

func TestLimitUpDownOnlyStockAPI(testingT *testing.T) {
	server, store := testServer(testingT, "")
	defer store.Close()
	snapshot := limitup.Snapshot{
		TradeDate: "2026-08-03", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
		FetchedAt: time.Date(2026, 8, 3, 16, 0, 0, 0, limitup.Shanghai()), DownCount: 2,
		Events: []limitup.Event{
			{TradeDate: "2026-08-03", Code: "000003", Name: "丙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolDown},
			{TradeDate: "2026-08-03", Code: "000004", Name: "丁", MarketID: 33, MarketType: "HS", Pool: limitup.PoolDown},
		},
		RawPages: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
	}
	if err := store.SaveLimitUpSnapshot(context.Background(), snapshot); err != nil {
		testingT.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/stocks/000003?as_of=2026-08-03&event=down&min_overlap=1", nil))
	var result struct {
		Data limitup.Analysis `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		testingT.Fatal(err)
	}
	if response.Code != http.StatusOK || result.Data.Event != limitup.EventDown || result.Data.Profile.DownDays != 1 ||
		result.Data.Profile.SealRate != nil || len(result.Data.Links) != 1 || result.Data.Links[0].Code != "000004" {
		testingT.Fatalf("invalid down-only API result: %d %s", response.Code, response.Body.String())
	}
}

type staticIntradaySource struct {
	snapshot limitup.IntradaySnapshot
	err      error
}

func (source staticIntradaySource) FetchSealedToday(context.Context, string) (limitup.IntradaySnapshot, error) {
	return source.snapshot, source.err
}

func (source staticIntradaySource) FetchIntradayToday(context.Context, string) (limitup.IntradaySnapshot, error) {
	return source.snapshot, source.err
}

type recordingLimitUpQuoteSource struct {
	mu     sync.Mutex
	codes  []string
	quotes map[string]limitup.LiveQuote
}

func (source *recordingLimitUpQuoteSource) ReadLiveQuotes(_ context.Context, codes []string) (map[string]limitup.LiveQuote, error) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.codes = append([]string(nil), codes...)
	return source.quotes, nil
}

type recordingLimitUpDarkMoneySource struct {
	calls int
	codes []string
}

func (source *recordingLimitUpDarkMoneySource) ReadLiveDarkMoney(_ context.Context, _ string, codes []string, at time.Time) (map[string]limitup.LiveDarkMoney, error) {
	source.calls++
	source.codes = append(source.codes, codes...)
	result := make(map[string]limitup.LiveDarkMoney, len(codes))
	for _, code := range codes {
		result[code] = limitup.LiveDarkMoney{Code: code, Available: true, DarkMoney: 1_000, SnapshotAt: at}
	}
	return result, nil
}

func TestLimitUpTodayNetworkExcludesTodayFromHistory(testingT *testing.T) {
	server, store := testServer(testingT, "")
	defer store.Close()
	ctx := context.Background()
	for _, snapshot := range []limitup.Snapshot{
		{
			TradeDate: "2026-11-04", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
			FetchedAt: time.Date(2026, 11, 4, 16, 0, 0, 0, limitup.Shanghai()), SealedCount: 1, TouchedCount: 1,
			Events: []limitup.Event{
				{TradeDate: "2026-11-04", Code: "000099", Name: "庚", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
			},
			RawPages: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
		},
		{
			TradeDate: "2026-11-05", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
			FetchedAt: time.Date(2026, 11, 5, 16, 0, 0, 0, limitup.Shanghai()), SealedCount: 3, TouchedCount: 3,
			Events: []limitup.Event{
				{TradeDate: "2026-11-05", Code: "000001", Name: "甲", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
				{TradeDate: "2026-11-05", Code: "000002", Name: "乙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
				{TradeDate: "2026-11-05", Code: "000003", Name: "丙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
			},
			RawPages: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
		},
		{
			TradeDate: "2026-11-06", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
			FetchedAt: time.Date(2026, 11, 6, 16, 0, 0, 0, limitup.Shanghai()), SealedCount: 3, TouchedCount: 3,
			Events: []limitup.Event{
				{TradeDate: "2026-11-06", Code: "000001", Name: "甲", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
				{TradeDate: "2026-11-06", Code: "000002", Name: "乙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
				{TradeDate: "2026-11-06", Code: "000003", Name: "丙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
			},
			RawPages: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
		},
		{
			// Today's closing archive may already exist when the page is opened
			// after 15:30. It must never contribute to the intraday graph.
			TradeDate: "2026-11-09", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
			FetchedAt: time.Date(2026, 11, 9, 16, 0, 0, 0, limitup.Shanghai()), SealedCount: 4, TouchedCount: 4,
			Events: []limitup.Event{
				{TradeDate: "2026-11-09", Code: "000001", Name: "甲", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
				{TradeDate: "2026-11-09", Code: "000002", Name: "乙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
				{TradeDate: "2026-11-09", Code: "000003", Name: "丙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
				{TradeDate: "2026-11-09", Code: "000004", Name: "丁", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
			},
			RawPages: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
		},
	} {
		if err := store.SaveLimitUpSnapshot(ctx, snapshot); err != nil {
			testingT.Fatal(err)
		}
	}
	focus := thsfocus.Snapshot{
		TradeDate: "2026-11-06", Source: thsfocus.Source, Scope: thsfocus.ScopeDefault,
		MarketScope: thsfocus.MarketScope, FetchedAt: time.Date(2026, 11, 6, 16, 45, 0, 0, limitup.Shanghai()),
		Blocks: []thsfocus.Block{{
			Code: "885517", Name: "机器人概念", LimitUpCount: 2,
			Stocks: []thsfocus.Stock{
				{Code: "000001", Name: "甲", MarketID: 33, Reason: "机器人"},
				{Code: "000002", Name: "乙", MarketID: 33, Reason: "机器人"},
			},
		}},
		Tabs: []thsfocus.Tab{
			{
				Name: "机器人", Rank: 1,
				Stocks: []thsfocus.TabStock{
					{Code: "000001", Name: "甲", MarketID: 33, Reason: "放量涨停", AbnormalReason: "机器人"},
					{Code: "000002", Name: "乙", MarketID: 33, Reason: "放量涨停", AbnormalReason: "机器人"},
					{Code: "000003", Name: "丙", MarketID: 33, Reason: "放量涨停", AbnormalReason: "机器人"},
				},
			},
			{
				// A second labeled universe member that never joins the mainline,
				// so the robot theme does not cover the whole labeled universe.
				Name: "备用题材", Rank: 2,
				Stocks: []thsfocus.TabStock{
					{Code: "000010", Name: "无关样本", MarketID: 33, Reason: "放量涨停"},
				},
			},
		},
		TabDateVerified: true,
		Ladder:          []thsfocus.Level{},
		Market:          json.RawMessage(`{"rise_fall":{"rise":100,"fall":200,"deuce":10,"limit_up":10,"limit_down":2}}`),
		Comparison:      json.RawMessage(`{"today_date":"2026-11-06"}`),
		Limitations:     []string{"测试空梯队"},
		RawPages: []json.RawMessage{
			json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`),
			json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`),
		},
	}
	if err := store.SaveThsFocus(ctx, focus); err != nil {
		testingT.Fatal(err)
	}
	snapshotAt := time.Date(2026, 11, 9, 10, 42, 0, 0, limitup.Shanghai())
	quoteSource := &recordingLimitUpQuoteSource{quotes: map[string]limitup.LiveQuote{
		"000003": {
			Code: "000003", Available: true, PreviousClose: 10, LatestPrice: 10.6, HighPrice: 10.7,
			ChangePct: 0.06, TurnoverRate: 0.032, VolumeRatio: floatTestPointer(1.4), Turnover: 100_000_000,
			QuoteTime: "10:42:00", FetchedAt: snapshotAt,
		},
	}}
	darkMoneySource := &recordingLimitUpDarkMoneySource{}
	server, err := New(store, server.calendar, server.logger, Options{
		ScanRatePerMinute:      10000,
		LimitUpQuoteSource:     quoteSource,
		LimitUpDarkMoneySource: darkMoneySource,
		LimitUpIntradaySource: staticIntradaySource{snapshot: limitup.IntradaySnapshot{
			TradeDate: "2026-11-09", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault, FetchedAt: snapshotAt,
			TradeStatus: "open", TradeStatusName: "交易中", SealedCount: 3,
			Events: []limitup.Event{
				{TradeDate: "2026-11-09", Code: "000001", Name: "甲", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
				{TradeDate: "2026-11-09", Code: "000002", Name: "乙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
				{TradeDate: "2026-11-09", Code: "000004", Name: "丁", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
			},
		}},
	})
	if err != nil {
		testingT.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/today-network?days=365&min_overlap=2&top=2", nil))
	var result struct {
		Data limitup.TodayNetwork `json:"data"`
		Meta struct {
			SnapshotOnly            bool           `json:"snapshot_only"`
			HistoryExcludesToday    bool           `json:"history_excludes_today"`
			SnapshotFetchedAt       string         `json:"snapshot_fetched_at"`
			LiveDarkMoneyStatus     string         `json:"live_dark_money_status"`
			CandidateQuoteReadCount int            `json:"candidate_quote_read_count"`
			DarkMoneyRequestedCount int            `json:"dark_money_requested_count"`
			ScoreVersion            string         `json:"score_version"`
			RankBasis               string         `json:"rank_basis"`
			QuoteStatus             string         `json:"quote_status"`
			CommonLimitUpDays       int            `json:"common_limit_up_days"`
			ThemeCoverage           map[string]any `json:"theme_coverage"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		testingT.Fatal(err)
	}
	if response.Code != http.StatusOK || result.Data.SealedCount != 3 || result.Data.HistoryAsOf != "2026-11-06" ||
		result.Data.Coverage.ObservedDays != 3 || !result.Meta.SnapshotOnly || !result.Meta.HistoryExcludesToday ||
		result.Meta.SnapshotFetchedAt == "" || result.Meta.LiveDarkMoneyStatus != "disabled" ||
		result.Meta.CandidateQuoteReadCount != 1 ||
		result.Meta.DarkMoneyRequestedCount != 0 ||
		result.Meta.ScoreVersion != "today-core-v2" || result.Meta.RankBasis != "live_events_local_history" ||
		result.Meta.QuoteStatus != "ready" || result.Meta.CommonLimitUpDays != 3 ||
		result.Meta.ThemeCoverage == nil {
		testingT.Fatalf("unexpected today network result: %d %s", response.Code, response.Body.String())
	}
	for _, member := range result.Data.Members {
		if member.Code == "000003" {
			testingT.Fatal("a stock that is no longer sealed leaked into today's graph")
		}
		if member.Code != "000004" && member.SealDays != 2 {
			testingT.Fatalf("today's archive leaked into member history: %+v", member)
		}
	}
	if len(result.Data.Cores) != 2 || result.Data.Cores[0].Member.Code != "000001" {
		testingT.Fatalf("unexpected today's core ranking: %+v", result.Data.Cores)
	}
	if len(result.Data.Candidates) != 1 || result.Data.Candidates[0].Code != "000003" ||
		!result.Data.Candidates[0].LiveAvailable ||
		result.Data.Candidates[0].LimitRatio != 10 || !result.Data.LiveCandidate || result.Data.LiveUnavailable {
		testingT.Fatalf("unexpected non-sealed candidates: %+v", result.Data.Candidates)
	}
	if result.Data.Candidates[0].Score <= 0 || len(result.Data.Candidates[0].ThemeEvidence) != 1 {
		testingT.Fatalf("the labeled candidate must carry direction evidence: %+v", result.Data.Candidates[0])
	}
	if len(quoteSource.codes) != 1 || quoteSource.codes[0] != "000003" {
		testingT.Fatalf("live quotes must be requested for the final candidate only: %+v", quoteSource.codes)
	}
	if darkMoneySource.calls != 0 {
		testingT.Fatalf("today-core v2 must not request dark money automatically: calls=%d", darkMoneySource.calls)
	}
	if len(result.Data.ThemeMainline) != 1 || result.Data.ThemeMainline[0].Code != "机器人" ||
		result.Data.ThemeMainline[0].MemberCount != 2 ||
		result.Data.ThemeMainline[0].Weight <= 0 || result.Data.ThemeMainline[0].Weight >= 1 {
		testingT.Fatalf("unexpected THS theme mainline: %+v", result.Data.ThemeMainline)
	}
	for _, member := range result.Data.Members {
		if member.Code == "000001" && (len(member.ThemeTags) != 1 || member.ThemeNeighborCount != 1) {
			testingT.Fatalf("THS theme tags were not wired into today members: %+v", member)
		}
	}
}

func floatTestPointer(value float64) *float64 {
	return &value
}

func TestLimitUpTodayNetworkRequiresIntradaySource(testingT *testing.T) {
	server, store := testServer(testingT, "")
	defer store.Close()
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/today-network", nil))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "limit_up_intraday_unavailable") {
		testingT.Fatalf("missing intraday source must be explicit: %d %s", response.Code, response.Body.String())
	}
}

func TestLimitUpQualityDistinguishesStates(testingT *testing.T) {
	server, store := testServer(testingT, "")
	defer store.Close()
	ctx := context.Background()

	server.limitUpArchiveScheduled = false
	quality := readLimitUpQuality(testingT, server, "2026-08-03")
	if quality.Status != limitup.ArchiveStatusDisabled || quality.Scheduled {
		testingT.Fatalf("disabled state was not explicit: %+v", quality)
	}

	server.limitUpArchiveScheduled = true
	quality = readLimitUpQuality(testingT, server, "2026-08-03")
	if quality.Status != limitup.ArchiveStatusNotCollected || !quality.Scheduled {
		testingT.Fatalf("not_collected state was not explicit: %+v", quality)
	}

	startedAt := time.Date(2026, 8, 3, 16, 0, 0, 0, limitup.Shanghai())
	run := repository.CollectionRun{
		RunID: "quality-failed", SnapshotAt: startedAt, SnapshotKind: graymarket.SnapshotLimitUpEvents,
		RankType: graymarket.RankStock, Status: repository.RunRunning, RequestedDate: "2026-08-03",
		AttemptCount: 1, StartedAt: startedAt,
	}
	if err := store.StartLimitUpRun(ctx, run, limitup.ScopeDefault); err != nil {
		testingT.Fatal(err)
	}
	finishedAt := startedAt.Add(time.Minute)
	run.Status, run.FinishedAt = repository.RunFailed, &finishedAt
	run.ErrorCode, run.ErrorMessage = "upstream_error", "source unavailable"
	if err := store.FinishRun(ctx, run); err != nil {
		testingT.Fatal(err)
	}
	quality = readLimitUpQuality(testingT, server, "2026-08-03")
	if quality.Status != limitup.ArchiveStatusFailed || quality.LastRun == nil || quality.LastRun.ErrorCode != "upstream_error" {
		testingT.Fatalf("failed state or run details were lost: %+v", quality)
	}

	completeAt := time.Date(2026, 8, 4, 16, 0, 0, 0, limitup.Shanghai())
	completeSnapshot := limitup.Snapshot{
		TradeDate: "2026-08-04", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
		FetchedAt: completeAt, RawPages: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
	}
	if err := store.SaveLimitUpSnapshot(ctx, completeSnapshot); err != nil {
		testingT.Fatal(err)
	}
	quality = readLimitUpQuality(testingT, server, "2026-08-04")
	if quality.Status != limitup.ArchiveStatusComplete || !quality.Complete || quality.Day == nil || quality.Day.DownCount != 0 {
		testingT.Fatalf("complete zero-event day was not published: %+v", quality)
	}
	server.limitUpArchiveScheduled = false
	quality = readLimitUpQuality(testingT, server, "2026-08-04")
	if quality.Status != limitup.ArchiveStatusComplete {
		testingT.Fatalf("published archive must remain complete when automatic scheduling is off: %+v", quality)
	}
}

func readLimitUpQuality(testingT *testing.T, server *Server, tradeDate string) limitup.ArchiveQuality {
	testingT.Helper()
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/quality?trade_date="+tradeDate, nil))
	if response.Code != http.StatusOK {
		testingT.Fatalf("quality request failed: %d %s", response.Code, response.Body.String())
	}
	var result struct {
		Data limitup.ArchiveQuality `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		testingT.Fatal(err)
	}
	return result.Data
}

type instrumentedTodayStore struct {
	*sqlite.Store
	mu                     sync.Mutex
	accumulatedErr         error
	windowReads            int
	accumulatedReads       int
	fallbackWindowReads    int
	boardRelationBatchRuns int
}

func (s *instrumentedTodayStore) ReadLimitUpWindow(ctx context.Context, fromDate, asOf, scope string) (limitup.Dataset, error) {
	s.mu.Lock()
	s.windowReads++
	s.mu.Unlock()
	return s.Store.ReadLimitUpWindow(ctx, fromDate, asOf, scope)
}

func (s *instrumentedTodayStore) ReadAccumulatedThemeProfiles(
	ctx context.Context, asOf, scope string, codes []string,
) ([]limitup.ThemeStockProfile, limitup.ThemeCoverage, error) {
	s.mu.Lock()
	s.accumulatedReads++
	err := s.accumulatedErr
	s.mu.Unlock()
	if err != nil {
		return nil, limitup.ThemeCoverage{}, err
	}
	return s.Store.ReadAccumulatedThemeProfiles(ctx, asOf, scope, codes)
}

func (s *instrumentedTodayStore) ReadThemeProfiles(
	ctx context.Context, fromDate, asOf, scope string, codes []string,
) ([]limitup.ThemeStockProfile, error) {
	s.mu.Lock()
	s.fallbackWindowReads++
	s.mu.Unlock()
	return s.Store.ReadThemeProfiles(ctx, fromDate, asOf, scope, codes)
}

func (s *instrumentedTodayStore) StockBoardRelationsBatch(
	ctx context.Context, codes []string, asOf string,
) ([]graymarket.StockBoardRelation, error) {
	s.mu.Lock()
	s.boardRelationBatchRuns++
	s.mu.Unlock()
	return s.Store.StockBoardRelationsBatch(ctx, codes, asOf)
}

func TestLimitUpTodayNetworkFailsFastOnAccumulatedThemeErrorAndCachesStaticHistory(t *testing.T) {
	baseServer, store := testServer(t, "")
	defer store.Close()
	ctx := context.Background()
	snapshot := limitup.Snapshot{
		TradeDate: "2026-11-06", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
		FetchedAt: time.Date(2026, 11, 6, 16, 0, 0, 0, limitup.Shanghai()), SealedCount: 2, TouchedCount: 2,
		Events: []limitup.Event{
			{TradeDate: "2026-11-06", Code: "000001", Name: "甲", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
			{TradeDate: "2026-11-06", Code: "000002", Name: "乙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
		},
		RawPages: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
	}
	if err := store.SaveLimitUpSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	wrapped := &instrumentedTodayStore{Store: store, accumulatedErr: errors.New("sqlite IO error")}
	snapshotAt := time.Date(2026, 11, 9, 10, 42, 0, 0, limitup.Shanghai())
	intraday := staticIntradaySource{snapshot: limitup.IntradaySnapshot{
		TradeDate: "2026-11-09", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault, FetchedAt: snapshotAt,
		TradeStatus: "open", TradeStatusName: "交易中", SealedCount: 2,
		Events: []limitup.Event{
			{TradeDate: "2026-11-09", Code: "000001", Name: "甲", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
			{TradeDate: "2026-11-09", Code: "000002", Name: "乙", MarketID: 33, MarketType: "HS", Pool: limitup.PoolSealed},
		},
	}}
	server, err := New(wrapped, baseServer.calendar, baseServer.logger, Options{
		ScanRatePerMinute:     10000,
		LimitUpIntradaySource: intraday,
	})
	if err != nil {
		t.Fatal(err)
	}

	failedResp := httptest.NewRecorder()
	server.Handler().ServeHTTP(failedResp, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/today-network", nil))
	if failedResp.Code != http.StatusServiceUnavailable || !strings.Contains(failedResp.Body.String(), "limit_up_theme_unavailable") {
		t.Fatalf("expected 503 limit_up_theme_unavailable, got %d %s", failedResp.Code, failedResp.Body.String())
	}
	if wrapped.fallbackWindowReads != 0 {
		t.Fatalf("accumulated error must fail fast without falling back to ReadThemeProfiles: %d", wrapped.fallbackWindowReads)
	}

	// Clear error (empty accumulated theme DB -> 0 rows) and verify:
	// 1) ReadThemeProfiles is NOT called redundantly;
	// 2) StockBoardRelationsBatch runs once per request (not twice);
	// 3) Static history cache reuses ReadLimitUpWindow & ReadAccumulatedThemeProfiles across top/candidates changes.
	wrapped.mu.Lock()
	wrapped.accumulatedErr = nil
	wrapped.windowReads = 0
	wrapped.accumulatedReads = 0
	wrapped.boardRelationBatchRuns = 0
	wrapped.mu.Unlock()

	firstOK := httptest.NewRecorder()
	server.Handler().ServeHTTP(firstOK, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/today-network?top=3&candidates=10", nil))
	if firstOK.Code != http.StatusOK {
		t.Fatalf("first today-network failed: %d %s", firstOK.Code, firstOK.Body.String())
	}
	if wrapped.fallbackWindowReads != 0 {
		t.Fatalf("empty accumulated theme read must not redundantly query ReadThemeProfiles: %d", wrapped.fallbackWindowReads)
	}
	if wrapped.boardRelationBatchRuns != 1 {
		t.Fatalf("expected single StockBoardRelationsBatch call per request, got %d", wrapped.boardRelationBatchRuns)
	}

	secondOK := httptest.NewRecorder()
	server.Handler().ServeHTTP(secondOK, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/today-network?top=5&candidates=20&min_overlap=3", nil))
	if secondOK.Code != http.StatusOK {
		t.Fatalf("second today-network failed: %d %s", secondOK.Code, secondOK.Body.String())
	}
	if wrapped.windowReads != 1 || wrapped.accumulatedReads != 1 {
		t.Fatalf("static history cache did not reuse parsed dataset/themes: windowReads=%d accumulatedReads=%d",
			wrapped.windowReads, wrapped.accumulatedReads)
	}
}

type blockingIntradaySource struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingIntradaySource) FetchSealedToday(ctx context.Context, _ string) (limitup.IntradaySnapshot, error) {
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
	case <-ctx.Done():
		return limitup.IntradaySnapshot{}, ctx.Err()
	}
	return limitup.IntradaySnapshot{
		TradeDate: "2026-11-09", Source: limitup.SourceTHS, Scope: limitup.ScopeDefault,
		FetchedAt: time.Date(2026, 11, 9, 10, 42, 0, 0, limitup.Shanghai()),
		TradeStatus: "open", TradeStatusName: "交易中",
	}, nil
}

func TestLimitUpSplitGatesDoNotBlockDarkMoneyOrOverviewDuringTodayNetwork(t *testing.T) {
	baseServer, store := testServer(t, "")
	defer store.Close()
	blocker := &blockingIntradaySource{entered: make(chan struct{}), release: make(chan struct{})}
	dark := &recordingLimitUpDarkMoneySource{}
	server, err := New(store, baseServer.calendar, baseServer.logger, Options{
		NormalRatePerMinute:    10000,
		ScanRatePerMinute:      10000,
		LimitUpIntradaySource:  blocker,
		LimitUpDarkMoneySource: dark,
	})
	if err != nil {
		t.Fatal(err)
	}
	todayDone := make(chan struct{})
	go func() {
		defer close(todayDone)
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/today-network", nil))
	}()
	<-blocker.entered

	busyRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(busyRec, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/today-network", nil))
	if busyRec.Code != http.StatusServiceUnavailable || !strings.Contains(busyRec.Body.String(), "limit_up_busy") {
		t.Fatalf("second today-network should hit 1-slot gate: %d %s", busyRec.Code, busyRec.Body.String())
	}

	overviewRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(overviewRec, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/overview?as_of=2026-11-06", nil))
	if overviewRec.Code != http.StatusOK {
		t.Fatalf("overview should not be blocked by today-network gate: %d %s", overviewRec.Code, overviewRec.Body.String())
	}

	darkRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(darkRec, httptest.NewRequest(
		http.MethodGet, "/api/v1/limit-up/stocks/000001/dark-money?trade_date=2026-11-06&at=10:40", nil,
	))
	if darkRec.Code != http.StatusOK {
		t.Fatalf("single-stock dark-money should not be blocked by today-network gate: %d %s", darkRec.Code, darkRec.Body.String())
	}

	close(blocker.release)
	<-todayDone
}
