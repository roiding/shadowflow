package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/limitup"
)

type boardThemeFallbackReader interface {
	StockBoardRelationsBatch(context.Context, []string, string) ([]graymarket.StockBoardRelation, error)
	CurrentBoardMembershipStats(context.Context) (map[string]int, int, error)
}

type candidateHistoryReader interface {
	ReadCandidateHistoryMetrics(context.Context, string, []string, int, int) (map[string]limitup.CandidateHistoryMetrics, error)
}

func limitUpQuery(request *http.Request) (limitup.Query, error) {
	values := request.URL.Query()
	allowed := map[string]bool{"as_of": true, "days": true, "scope": true, "event": true, "min_overlap": true, "limit": true, "order": true}
	for key, entries := range values {
		if !allowed[key] || len(entries) != 1 {
			return limitup.Query{}, fmt.Errorf("%w: unsupported or repeated query parameter", limitup.ErrInvalid)
		}
	}
	query := limitup.Query{AsOf: values.Get("as_of"), Scope: values.Get("scope"), Event: values.Get("event"),
		Order: strings.TrimSpace(values.Get("order"))}
	for key, target := range map[string]*int{"days": &query.Days, "min_overlap": &query.MinOverlap, "limit": &query.Limit} {
		if !values.Has(key) {
			continue
		}
		parsed, err := strconv.Atoi(values.Get(key))
		if err != nil || parsed < 1 {
			return limitup.Query{}, fmt.Errorf("%w: %s must be a positive integer", limitup.ErrInvalid, key)
		}
		*target = parsed
	}
	query, _, err := limitup.NormalizeQuery(query)
	return query, err
}

func (server *Server) limitUpOverview(response http.ResponseWriter, request *http.Request) {
	query, err := limitUpQuery(request)
	if err != nil {
		server.limitUpError(response, err)
		return
	}
	reader, available := server.store.(limitup.Reader)
	if !available {
		writeError(response, http.StatusServiceUnavailable, "limit_up_unavailable", "事件数据读取暂不可用")
		return
	}
	result, err := limitup.New(reader).Overview(request.Context(), query)
	if err != nil {
		server.limitUpError(response, err)
		return
	}
	writeJSON(response, http.StatusOK, envelope{Data: result})
}

func (server *Server) limitUpStock(response http.ResponseWriter, request *http.Request) {
	query, err := limitUpQuery(request)
	if err != nil {
		server.limitUpError(response, err)
		return
	}
	code := chi.URLParam(request, "code")
	if !limitup.ValidCode(code) {
		writeError(response, http.StatusBadRequest, "invalid_limit_up_request", "股票代码须为六位数字")
		return
	}
	reader, available := server.store.(limitup.Reader)
	if !available {
		writeError(response, http.StatusServiceUnavailable, "limit_up_unavailable", "事件数据读取暂不可用")
		return
	}
	result, err := limitup.New(reader).Analyze(request.Context(), query, code)
	if err != nil {
		server.limitUpError(response, err)
		return
	}
	if themeReader, ok := server.store.(limitup.ThemeReader); ok {
		themeAnalysis, themeErr := loadThemeAnalysis(request.Context(), themeReader, query, code, result.Links)
		if themeErr != nil {
			server.internalError(response, themeErr)
			return
		}
		if themeAnalysis.Profile.Code != "" {
			result.Theme = &themeAnalysis
		}
	}
	writeJSON(response, http.StatusOK, envelope{Data: result})
}

func loadThemeAnalysis(
	ctx context.Context,
	reader limitup.ThemeReader,
	query limitup.Query,
	code string,
	rawLinks []limitup.Link,
) (limitup.ThemeAnalysis, error) {
	normalized, from, err := limitup.NormalizeQuery(query)
	if err != nil {
		return limitup.ThemeAnalysis{}, err
	}
	profiles, err := reader.ReadThemeProfiles(ctx, from, normalized.AsOf, normalized.Scope, nil)
	if err != nil {
		return limitup.ThemeAnalysis{}, err
	}
	byCode := make(map[string]limitup.ThemeStockProfile, len(profiles))
	for _, profile := range profiles {
		byCode[profile.Code] = profile
	}
	rows, err := reader.ReadThemeCooccurrences(ctx, from, normalized.AsOf, normalized.Scope, code)
	if err != nil {
		return limitup.ThemeAnalysis{}, err
	}
	return limitup.BuildThemeAnalysis(code, byCode, rows, rawLinks), nil
}

func (server *Server) limitUpTodayNetwork(response http.ResponseWriter, request *http.Request) {
	totalStarted := time.Now()
	values := request.URL.Query()
	allowed := map[string]bool{"days": true, "scope": true, "min_overlap": true, "top": true, "candidates": true}
	for key, entries := range values {
		if !allowed[key] || len(entries) != 1 {
			writeError(response, http.StatusBadRequest, "invalid_limit_up_request", "unsupported or repeated query parameter")
			return
		}
	}
	days, minOverlap, top, candidates := 365, 2, 5, 20
	for key, target := range map[string]*int{"days": &days, "min_overlap": &minOverlap, "top": &top, "candidates": &candidates} {
		if value := values.Get(key); value != "" {
			parsed, err := strconv.Atoi(value)
			minimum := 1
			if key == "min_overlap" {
				minimum = 2
			}
			if err != nil || parsed < minimum {
				writeError(response, http.StatusBadRequest, "invalid_limit_up_request", key+" is below its minimum")
				return
			}
			*target = parsed
		}
	}
	if days > 366 || minOverlap > 20 || top > 20 || candidates > 50 {
		writeError(response, http.StatusBadRequest, "invalid_limit_up_request", "days must be 1..366, min_overlap 2..20, top 1..20, candidates 1..50")
		return
	}
	scope := values.Get("scope")
	if scope == "" {
		scope = server.limitUpScope
		if scope == "" {
			scope = limitup.ScopeDefault
		}
	}
	if !limitup.ValidScope(scope) {
		writeError(response, http.StatusBadRequest, "invalid_limit_up_request", "unsupported event scope")
		return
	}
	if server.limitUpIntraday == nil {
		writeError(response, http.StatusServiceUnavailable, "limit_up_intraday_unavailable", "盘中涨停快照数据源暂不可用")
		return
	}
	if server.limitUpHistoryDays == nil {
		writeError(response, http.StatusServiceUnavailable, "limit_up_history_unavailable", "历史涨停归档读取暂不可用")
		return
	}
	var snapshot limitup.IntradaySnapshot
	var err error
	if reader, ok := server.limitUpIntraday.(limitup.IntradayPoolsReader); ok {
		snapshot, err = reader.FetchIntradayToday(request.Context(), scope)
	} else {
		snapshot, err = server.limitUpIntraday.FetchSealedToday(request.Context(), scope)
	}
	if err != nil {
		server.limitUpError(response, err)
		return
	}
	snapshotDuration := time.Since(totalStarted)
	stageStarted := time.Now()
	historyDuration := time.Duration(0)
	themeDuration := time.Duration(0)
	boardDuration := time.Duration(0)
	var themeCoverage *limitup.ThemeCoverage
	themeReadAttempted := false
	themeReadFailed := false
	historyAsOf, err := server.limitUpHistoryDays.LatestLimitUpDay(request.Context(), snapshot.TradeDate, scope)
	if err != nil {
		server.internalError(response, err)
		return
	}
	snapshot.ArchivedThrough = historyAsOf
	history := limitup.Dataset{Days: []limitup.Day{}, Events: []limitup.Event{}}
	historyFrom := ""
	themeProfiles := make(map[string]limitup.ThemeStockProfile)
	var boardReader boardThemeFallbackReader
	var boardCounts map[string]int
	var boardDocuments int
	var boardStatsLoaded bool
	if historyAsOf != "" {
		asOf, _ := time.ParseInLocation("2006-01-02", historyAsOf, server.location)
		historyFrom = asOf.AddDate(0, 0, 1-days).Format("2006-01-02")
		reader, available := server.store.(limitup.Reader)
		if !available {
			writeError(response, http.StatusServiceUnavailable, "limit_up_history_unavailable", "历史涨停归档读取暂不可用")
			return
		}
		history, err = reader.ReadLimitUpWindow(request.Context(), historyFrom, historyAsOf, scope)
		if err != nil {
			server.limitUpError(response, err)
			return
		}
		historyDuration = time.Since(stageStarted)
		stageStarted = time.Now()
		// The accumulated label index is intentionally not truncated by the
		// 365-day event window: a label first observed before historyFrom
		// still establishes membership. The coverage metadata keeps the real
		// observation window so the UI cannot present it as a full-market
		// concept membership list.
		if accumulatedReader, ok := server.store.(limitup.ThemeAccumulatedReader); ok {
			themeReadAttempted = true
			profiles, coverage, themeErr := accumulatedReader.ReadAccumulatedThemeProfiles(
				request.Context(), historyAsOf, scope, nil,
			)
			if themeErr != nil {
				server.logger.Warn("read accumulated theme profiles", "error", themeErr)
				themeReadFailed = true
			} else {
				for _, profile := range profiles {
					themeProfiles[profile.Code] = profile
				}
				themeCoverage = &coverage
			}
		}
		if len(themeProfiles) == 0 {
			if themeReader, ok := server.store.(limitup.ThemeReader); ok {
				profiles, themeErr := themeReader.ReadThemeProfiles(request.Context(), historyFrom, historyAsOf, scope, nil)
				if themeErr != nil {
					server.internalError(response, themeErr)
					return
				}
				for _, profile := range profiles {
					themeProfiles[profile.Code] = profile
				}
			}
		}
		themeDuration = time.Since(stageStarted)
		stageStarted = time.Now()
	}
	if reader, ok := server.store.(boardThemeFallbackReader); ok {
		boardReader = reader
	}
	// The THS universe must describe the archived label index itself. Board
	// fallbacks are added below and would otherwise inflate U with stocks that
	// have no THS label at all. Scope is already part of accumulatedReader;
	// label days and per-theme m use the same as-of cross-section.
	thsUniverse := limitup.ThemeUniverseScope{ThemeMembership: map[string]int{}}
	for _, profile := range themeProfiles {
		hasTHSLabel := false
		seen := make(map[string]struct{}, len(profile.Tags))
		for _, tag := range profile.Tags {
			if (tag.Source != "" && tag.Source != limitup.ThemeSourceTHS) || tag.Code == "" {
				continue
			}
			if _, duplicate := seen[tag.Code]; duplicate {
				continue
			}
			seen[tag.Code] = struct{}{}
			hasTHSLabel = true
			thsUniverse.ThemeMembership[tag.Code]++
		}
		if hasTHSLabel {
			thsUniverse.Size++
		}
	}
	loadBoardFallbacks := func(codes []string) bool {
		if boardReader == nil || len(codes) == 0 {
			return false
		}
		if !boardStatsLoaded {
			counts, documents, boardErr := boardReader.CurrentBoardMembershipStats(request.Context())
			if boardErr != nil {
				server.logger.Warn("read Eastmoney board fallback statistics", "error", boardErr)
				boardReader = nil
				return false
			}
			boardCounts, boardDocuments, boardStatsLoaded = counts, documents, true
		}
		relations, boardErr := boardReader.StockBoardRelationsBatch(request.Context(), codes, snapshot.TradeDate)
		if boardErr != nil {
			server.logger.Warn("read Eastmoney board fallback relations", "error", boardErr)
			return false
		}
		memberships := make([]limitup.BoardMembership, 0, len(relations))
		for _, relation := range relations {
			memberships = append(memberships, limitup.BoardMembership{
				StockCode: relation.StockCode, StockName: relation.StockName,
				BoardCode: relation.BoardCode, BoardName: relation.BoardName,
				BoardType: string(relation.BoardType), SourceOrder: relation.SourceOrder,
			})
		}
		before := len(themeProfiles)
		themeProfiles = limitup.AddBoardThemeFallbacks(
			themeProfiles, codes, memberships, boardCounts, boardDocuments,
		)
		return len(themeProfiles) > before
	}
	memberCodes := make([]string, 0, len(snapshot.Events))
	for _, event := range snapshot.Events {
		memberCodes = append(memberCodes, event.Code)
	}
	candidateCodes := todayCandidateUniverse(snapshot, history)
	fallbackCodes := make([]string, 0)
	for _, code := range append(memberCodes, candidateCodes...) {
		profile, exists := themeProfiles[code]
		if !exists || len(profile.Tags) == 0 {
			fallbackCodes = append(fallbackCodes, code)
		}
	}
	loadBoardFallbacks(fallbackCodes)
	boardDuration = time.Since(stageStarted)
	stageStarted = time.Now()
	sealedTHS := 0
	for _, code := range memberCodes {
		profile, exists := themeProfiles[code]
		if !exists {
			continue
		}
		for _, tag := range profile.Tags {
			if (tag.Source == "" || tag.Source == limitup.ThemeSourceTHS) && tag.Code != "" {
				sealedTHS++
				break
			}
		}
	}
	themeUniverse := limitup.ThemeUniverse{THS: thsUniverse, SealedTHS: &sealedTHS}
	if boardStatsLoaded {
		themeUniverse.Board = &limitup.ThemeUniverseScope{
			Size: boardDocuments, ThemeMembership: boardCounts,
		}
		boardEligibilityKnown := false
		if boardReader != nil && len(memberCodes) > 0 {
			relations, boardErr := boardReader.StockBoardRelationsBatch(
				request.Context(), memberCodes, snapshot.TradeDate,
			)
			if boardErr != nil {
				server.logger.Warn("read all-sealed Eastmoney board eligibility", "error", boardErr)
				boardEligibilityKnown = false
			} else {
				eligible := 0
				memberships := make([]limitup.BoardMembership, 0, len(relations))
				for _, relation := range relations {
					memberships = append(memberships, limitup.BoardMembership{
						StockCode: relation.StockCode, StockName: relation.StockName,
						BoardCode: relation.BoardCode, BoardName: relation.BoardName,
						BoardType: string(relation.BoardType), SourceOrder: relation.SourceOrder,
					})
				}
				for _, code := range limitup.BoardEligibleStockCodes(
					memberCodes, memberships, boardCounts, boardDocuments,
				) {
					if code != "" {
						eligible++
					}
				}
				themeUniverse.SealedBoard = &eligible
				boardEligibilityKnown = true
			}
		} else if len(memberCodes) == 0 {
			zero := 0
			themeUniverse.SealedBoard = &zero
			boardEligibilityKnown = true
		}
		if !boardEligibilityKnown {
			// Do not let EvaluateTheme use a fallback-time member count as S.
			themeUniverse.SealedBoard = nil
		}
	}
	if len(themeProfiles) > 0 && thsUniverse.Size == 0 &&
		(boardReader == nil || !boardStatsLoaded) {
		writeError(response, http.StatusServiceUnavailable, "theme_scope_unavailable",
			"题材标签只有局部候选集，没有同一 scope 的可识别全集；无法计算主线集中度")
		return
	}
	input := limitup.TodayInput{
		Snapshot: snapshot, History: history, HistoryFrom: historyFrom,
		LookbackDays: days, MinOverlap: minOverlap, TopCores: top, CandidateLimit: candidates,
		ThemeProfiles: themeProfiles,
		ThemeUniverse: themeUniverse,
	}
	if dayMembershipReader, ok := server.store.(limitup.ThemeDayMembershipReader); ok {
		input.ThemeDayMembership = dayMembershipReader
	}
	result, err := limitup.AnalyzeToday(request.Context(), input)
	if err != nil {
		server.limitUpError(response, err)
		return
	}
	// Theme profiles come from the complete accumulated archive only. When
	// that read fails, do not silently substitute the 365-day label window:
	// that would change historical attribution while still looking complete.
	if themeReadAttempted && themeReadFailed {
		writeError(response, http.StatusServiceUnavailable, "theme_index_unavailable",
			"累计涨停题材索引读取失败；无法在缺失历史标签时可靠排名")
		return
	}
	if themeReadAttempted && themeCoverage == nil {
		writeError(response, http.StatusServiceUnavailable, "theme_index_unavailable",
			"累计涨停题材索引未返回完整覆盖")
		return
	}
	analyzeDuration := time.Since(stageStarted)
	stageStarted = time.Now()
	result, liveQuoteStatus, quoteReadCount := server.attachTodayDisplayQuotes(request.Context(), result)
	result.CandidateLimit = candidates
	result.QuoteStatus = liveQuoteStatus
	result.ThemeCoverage = themeCoverage
	rankingDuration := time.Since(stageStarted)
	server.logger.Info("today-network timings",
		"snapshot_ms", snapshotDuration.Milliseconds(),
		"history_ms", historyDuration.Milliseconds(),
		"theme_ms", themeDuration.Milliseconds(),
		"board_ms", boardDuration.Milliseconds(),
		"analyze_ms", analyzeDuration.Milliseconds(),
		"ranking_ms", rankingDuration.Milliseconds(),
		"total_ms", time.Since(totalStarted).Milliseconds())
	writeJSON(response, http.StatusOK, envelope{Data: result, Meta: map[string]any{
		"snapshot_only": true, "history_excludes_today": true,
		"snapshot_fetched_at": snapshot.FetchedAt, "live_candidates": result.LiveCandidate,
		"live_quote_status":          liveQuoteStatus,
		"live_dark_money_status":     "disabled",
		"score_version":              result.ScoreVersion,
		"rank_basis":                 result.RankBasis,
		"quote_status":               result.QuoteStatus,
		"quote_fetched_at":           result.QuoteFetchedAt,
		"quote_provider":             result.QuoteProvider,
		"theme_as_of":                historyAsOf,
		"theme_coverage":             result.ThemeCoverage,
		"common_limit_up_days":       result.CommonLimitUpDays,
		"candidate_quote_read_count": quoteReadCount,
		"dark_money_requested_count": result.DarkMoneyRequestedCount,
	}})
}

func todayCandidateUniverse(
	snapshot limitup.IntradaySnapshot,
	history limitup.Dataset,
) []string {
	members := make(map[string]struct{}, len(snapshot.Events))
	for _, event := range snapshot.Events {
		members[event.Code] = struct{}{}
	}
	codes := make(map[string]struct{})
	byDate := make(map[string][]string)
	for _, event := range history.Events {
		if event.Pool != limitup.PoolSealed {
			continue
		}
		byDate[event.TradeDate] = append(byDate[event.TradeDate], event.Code)
	}
	for _, dayCodes := range byDate {
		hasMember := false
		for _, code := range dayCodes {
			if _, isMember := members[code]; isMember {
				hasMember = true
				break
			}
		}
		if !hasMember {
			continue
		}
		for _, code := range dayCodes {
			if _, isMember := members[code]; isMember {
				continue
			}
			codes[code] = struct{}{}
		}
	}
	result := make([]string, 0, len(codes))
	for code := range codes {
		result = append(result, code)
	}
	sort.Strings(result)
	return result
}

func (server *Server) limitUpError(response http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, limitup.ErrInvalid):
		writeError(response, http.StatusBadRequest, "invalid_limit_up_request", err.Error())
	case errors.Is(err, limitup.ErrMissing):
		writeError(response, http.StatusNotFound, "limit_up_stock_not_found", "所选范围内没有该股票的已完整采集事件")
	default:
		server.internalError(response, err)
	}
}

func (server *Server) limitUpQuality(response http.ResponseWriter, request *http.Request) {
	values := request.URL.Query()
	for key, entries := range values {
		if key != "trade_date" && key != "scope" || len(entries) != 1 {
			writeError(response, http.StatusBadRequest, "invalid_limit_up_request", "unsupported or repeated query parameter")
			return
		}
	}
	tradeDate, valid := dateParam(response, values.Get("trade_date"))
	if !valid {
		return
	}
	configuredScope := server.limitUpScope
	if configuredScope == "" {
		configuredScope = limitup.ScopeDefault
	}
	scope := values.Get("scope")
	if scope == "" {
		scope = configuredScope
	}
	if !limitup.ValidScope(scope) {
		writeError(response, http.StatusBadRequest, "invalid_limit_up_request", "unsupported event scope")
		return
	}
	reader, available := server.store.(limitup.QualityReader)
	if !available {
		writeError(response, http.StatusServiceUnavailable, "limit_up_unavailable", "事件归档状态暂不可用")
		return
	}
	quality, err := reader.LimitUpArchiveQuality(request.Context(), tradeDate, scope)
	if err != nil {
		server.limitUpError(response, err)
		return
	}
	quality.Scheduled = server.limitUpArchiveScheduled && scope == configuredScope
	if !quality.Scheduled && quality.Status == limitup.ArchiveStatusNotCollected {
		quality.Status = limitup.ArchiveStatusDisabled
	}
	writeJSON(response, http.StatusOK, envelope{Data: quality})
}

func limitUpConcurrencyGate() func(http.Handler) http.Handler {
	slots := make(chan struct{}, 1)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				next.ServeHTTP(response, request)
			default:
				response.Header().Set("Retry-After", "1")
				writeError(response, http.StatusServiceUnavailable, "limit_up_busy", "股票研究正在计算，请稍后重试")
			}
		})
	}
}
