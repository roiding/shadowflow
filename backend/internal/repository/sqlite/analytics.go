package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

const (
	dailyFeatureVersion = "daily-features-v2"
	futureLabelVersion  = "future-returns-unadjusted-v2"
	maxFeatureHistory   = 60
	maxLabelHorizon     = 20
)

var labelHorizons = []int{1, 3, 5, 10, 20}

type revisionRef struct {
	repository.ArchiveRevision
}

type featureKey struct {
	rankType graymarket.RankType
	market   int64
	code     string
}

type historicalRecord struct {
	rank            int64
	turnover        int64
	darkMoney       int64
	mainMoneyInflow int64
}

type curveValues struct {
	dark []int64
}

type derivedCurve struct {
	available        bool
	morningShare     float64
	afternoonShare   float64
	lateShare        float64
	maxInflowIndex   int
	maxOutflowIndex  int
	tailAcceleration int64
	maxDrawdown      int64
	reversal         bool
}

func buildAnalyticsForRevision(ctx context.Context, tx *sql.Tx, calendar *tradingcalendar.Calendar, revisionID, tradeDate string) error {
	// Without an explicit exchange calendar the date-derived features and
	// labels stay unavailable instead of silently using weekday arithmetic;
	// archives and money stages are unaffected.
	if calendar == nil {
		return nil
	}
	historyCache := make(map[string]map[featureKey]historicalRecord, maxFeatureHistory*2)
	if err := buildDailyFeatures(ctx, tx, calendar, revisionID, tradeDate, historyCache); err != nil {
		return err
	}
	refs, err := loadAllCurrentRevisionRefs(ctx, tx)
	if err != nil {
		return err
	}
	throughDate := tradeDate
	following := 0
	// A corrected or newly inserted day contributes to the following 59
	// sixty-day windows. Rebuild them in the same transaction as the seal.
	for _, ref := range refs {
		if ref.TradeDate <= tradeDate {
			continue
		}
		if following >= maxFeatureHistory-1 {
			break
		}
		if err := buildDailyFeatures(ctx, tx, calendar, ref.RevisionID, ref.TradeDate, historyCache); err != nil {
			return err
		}
		throughDate = ref.TradeDate
		following++
	}
	return rebuildFutureLabels(ctx, tx, calendar, tradeDate, throughDate)
}

func buildDailyFeatures(ctx context.Context, tx *sql.Tx, calendar *tradingcalendar.Calendar, revisionID, tradeDate string, historyCache map[string]map[featureKey]historicalRecord) error {
	refs, err := loadCurrentRevisionRefs(ctx, tx, tradeDate, maxFeatureHistory)
	if err != nil {
		return err
	}
	if len(refs) == 0 || refs[0].RevisionID != revisionID {
		return fmt.Errorf("revision %s is not current for %s", revisionID, tradeDate)
	}
	current, err := loadArchiveRecordMap(ctx, tx, tradeDate)
	if err != nil {
		return err
	}
	history := make([]map[featureKey]historicalRecord, 0, len(refs))
	for _, ref := range refs {
		records, cached := historyCache[ref.TradeDate]
		if !cached {
			records, err = loadArchiveHistoryMap(ctx, tx, ref.TradeDate)
			if err != nil {
				return err
			}
			if historyCache != nil {
				historyCache[ref.TradeDate] = records
			}
		}
		history = append(history, records)
	}
	// Rolling windows count exchange trading days, not archived days: a
	// missing archive must break the window instead of silently stretching
	// it further into the past.
	chain := calendarChainLength(calendar, refs)
	// source_revisions_json describes exactly the calendar-contiguous history
	// used by the feature row. Do not include older refs beyond a market-data
	// gap merely to fill a sixty-item budget.
	refs = refs[:min(chain, len(refs))]
	industries, err := loadPrimaryIndustries(ctx, tx, tradeDate)
	if err != nil {
		return err
	}
	curves, err := loadArchiveCurves(ctx, tx, tradeDate)
	if err != nil {
		return err
	}

	crossRank := make(map[graymarket.RankType][]float64)
	crossTurnover := make(map[graymarket.RankType][]float64)
	crossDarkMoney := make(map[graymarket.RankType][]float64)
	for _, record := range current {
		crossRank[record.RankType] = append(crossRank[record.RankType], -float64(record.Rank))
		crossTurnover[record.RankType] = append(crossTurnover[record.RankType], float64(record.Turnover))
		crossDarkMoney[record.RankType] = append(crossDarkMoney[record.RankType], float64(record.DarkMoney))
	}
	for rankType := range crossRank {
		sort.Float64s(crossRank[rankType])
		sort.Float64s(crossTurnover[rankType])
		sort.Float64s(crossDarkMoney[rankType])
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM daily_feature WHERE revision_id=?`, revisionID); err != nil {
		return err
	}
	statement, err := tx.PrepareContext(ctx, `INSERT INTO daily_feature
(revision_id,trade_date,rank_type,market,code,name,primary_industry_code,
signed_dark_activity,capital_intensity,control_coefficient,rank_percentile,
turnover_percentile,dark_money_percentile,self_turnover_percentile_5,
self_turnover_percentile_10,self_turnover_percentile_20,self_turnover_percentile_60,
self_dark_money_percentile_5,self_dark_money_percentile_10,self_dark_money_percentile_20,
self_dark_money_percentile_60,rank_change_1,consecutive_inflow_days,money_acceleration,
curve_available,morning_dark_share,afternoon_dark_share,late_dark_share,
max_inflow_minute_index,max_outflow_minute_index,tail_acceleration,max_dark_drawdown,
intraday_reversal,price_money_divergence)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer statement.Close()

	keys := make([]featureKey, 0, len(current))
	for key := range current {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].rankType != keys[j].rankType {
			return keys[i].rankType < keys[j].rankType
		}
		if keys[i].market != keys[j].market {
			return keys[i].market < keys[j].market
		}
		return keys[i].code < keys[j].code
	})
	for _, key := range keys {
		record := current[key]
		signedActivity := record.DarkActivity
		if record.DarkMoney < 0 {
			signedActivity = -signedActivity
		}
		capitalIntensity, controlCoefficient := 0.0, 0.0
		if record.Turnover != 0 {
			capitalIntensity = float64(record.MainMoneyInflow) / float64(record.Turnover)
			controlCoefficient = float64(record.RegularMoney+record.DarkMoney) / float64(record.Turnover) * 100
		}
		rankChange, acceleration := int64(0), int64(0)
		if chain >= 2 {
			if previous, ok := history[1][key]; ok {
				rankChange = previous.rank - record.Rank
			}
		}
		if chain >= 3 {
			previous, previousOK := history[1][key]
			older, olderOK := history[2][key]
			if previousOK && olderOK {
				acceleration = record.MainMoneyInflow - 2*previous.mainMoneyInflow + older.mainMoneyInflow
			}
		}
		consecutive := 0
		for _, rows := range history[:min(chain, len(history))] {
			historical, ok := rows[key]
			if !ok || historical.mainMoneyInflow <= 0 {
				break
			}
			consecutive++
		}
		curve := deriveCurve(curves[key])
		priceDivergence := curve.available && record.ChangePct != 0 &&
			len(curves[key].dark) == 48 && float64(curves[key].dark[47])*record.ChangePct < 0
		industryCode := ""
		if key.rankType == graymarket.RankStock {
			industryCode = industries[key.code]
		}
		if _, err := statement.ExecContext(ctx,
			revisionID, tradeDate, string(key.rankType), key.market, key.code, record.Name, industryCode,
			signedActivity, capitalIntensity, controlCoefficient,
			percentileSorted(-float64(record.Rank), crossRank[key.rankType]),
			percentileSorted(float64(record.Turnover), crossTurnover[key.rankType]),
			percentileSorted(float64(record.DarkMoney), crossDarkMoney[key.rankType]),
			historicalPercentile(history, chain, key, 5, func(item historicalRecord) float64 { return float64(item.turnover) }),
			historicalPercentile(history, chain, key, 10, func(item historicalRecord) float64 { return float64(item.turnover) }),
			historicalPercentile(history, chain, key, 20, func(item historicalRecord) float64 { return float64(item.turnover) }),
			historicalPercentile(history, chain, key, 60, func(item historicalRecord) float64 { return float64(item.turnover) }),
			historicalPercentile(history, chain, key, 5, func(item historicalRecord) float64 { return float64(item.darkMoney) }),
			historicalPercentile(history, chain, key, 10, func(item historicalRecord) float64 { return float64(item.darkMoney) }),
			historicalPercentile(history, chain, key, 20, func(item historicalRecord) float64 { return float64(item.darkMoney) }),
			historicalPercentile(history, chain, key, 60, func(item historicalRecord) float64 { return float64(item.darkMoney) }),
			rankChange, consecutive, acceleration, boolInt(curve.available),
			curve.morningShare, curve.afternoonShare, curve.lateShare,
			curve.maxInflowIndex, curve.maxOutflowIndex, curve.tailAcceleration,
			curve.maxDrawdown, boolInt(curve.reversal), boolInt(priceDivergence)); err != nil {
			return err
		}
	}
	sourceJSON, err := json.Marshal(refs)
	if err != nil {
		return err
	}
	calendarWindow := make([]string, 0, maxFeatureHistory)
	currentDate := tradeDate
	for len(calendarWindow) < maxFeatureHistory {
		if !calendar.Covers(currentDate) || !calendar.IsTradingDay(mustParseTradingDate(currentDate)) {
			break
		}
		calendarWindow = append(calendarWindow, currentDate)
		previous, ok := previousTradingDayOf(calendar, currentDate)
		if !ok {
			break
		}
		currentDate = previous
	}
	calendarWindowJSON, err := json.Marshal(calendarWindow)
	if err != nil {
		return err
	}
	generatedAt := formatTimestamp(time.Now())
	if _, err := tx.ExecContext(ctx, `INSERT INTO daily_feature_set
(revision_id,trade_date,feature_version,source_revisions_json,calendar_window_json,generated_at)
VALUES (?,?,?,?,?,?) ON CONFLICT(revision_id) DO UPDATE SET
trade_date=excluded.trade_date,feature_version=excluded.feature_version,
source_revisions_json=excluded.source_revisions_json,
calendar_window_json=excluded.calendar_window_json,generated_at=excluded.generated_at`,
		revisionID, tradeDate, dailyFeatureVersion, string(sourceJSON),
		string(calendarWindowJSON), generatedAt); err != nil {
		return err
	}
	return nil
}

func (s *Store) RebuildAnalytics(ctx context.Context, revisionID string) error {
	calendar, err := s.requiredAnalyticsCalendar()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Analytics are derived from the single mutable raw tables. Only the
	// current revision has data that can truthfully back a rebuild. Known but
	// superseded/dirty revisions remain metadata-readable only.
	tradeDate, err := archiveTradeDateByRevision(ctx, tx, revisionID)
	if err != nil {
		return err
	}
	if err := verifyArchiveRevisionContent(ctx, tx, revisionID, tradeDate); err != nil {
		return err
	}
	if calendar == nil || !calendar.Covers(tradeDate) {
		return fmt.Errorf("trade date %s is outside analytics calendar coverage", tradeDate)
	}
	if err := buildAnalyticsForRevision(ctx, tx, calendar, revisionID, tradeDate); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DailyFeatures(ctx context.Context, tradeDate, revisionID string, rankType graymarket.RankType) ([]repository.DailyFeature, repository.DailyFeatureSet, error) {
	if revisionID == "" {
		if err := s.readDB().QueryRowContext(ctx, `SELECT revision_id FROM daily_archive_current WHERE trade_date=?`, tradeDate).Scan(&revisionID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return []repository.DailyFeature{}, repository.DailyFeatureSet{}, nil
			}
			return nil, repository.DailyFeatureSet{}, err
		}
	}
	var set repository.DailyFeatureSet
	var sourceJSON, calendarWindowJSON, generatedAt string
	err := s.readDB().QueryRowContext(ctx, `SELECT revision_id,trade_date,feature_version,
source_revisions_json,calendar_window_json,generated_at
FROM daily_feature_set WHERE revision_id=?`, revisionID).
		Scan(&set.RevisionID, &set.TradeDate, &set.FeatureVersion, &sourceJSON,
			&calendarWindowJSON, &generatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return []repository.DailyFeature{}, set, nil
	}
	if err != nil {
		return nil, set, err
	}
	if err := json.Unmarshal([]byte(sourceJSON), &set.SourceRevisions); err != nil {
		return nil, set, err
	}
	if err := json.Unmarshal([]byte(calendarWindowJSON), &set.CalendarWindow); err != nil {
		return nil, set, err
	}
	set.GeneratedAt, err = time.Parse(timestampLayout, generatedAt)
	if err != nil {
		return nil, set, err
	}
	where := "revision_id=?"
	args := []any{revisionID}
	if rankType != "" {
		where += " AND rank_type=?"
		args = append(args, string(rankType))
	}
	rows, err := s.readDB().QueryContext(ctx, `SELECT revision_id,trade_date,rank_type,market,code,name,
primary_industry_code,signed_dark_activity,capital_intensity,control_coefficient,
rank_percentile,turnover_percentile,dark_money_percentile,self_turnover_percentile_5,
self_turnover_percentile_10,self_turnover_percentile_20,self_turnover_percentile_60,
self_dark_money_percentile_5,self_dark_money_percentile_10,self_dark_money_percentile_20,
self_dark_money_percentile_60,rank_change_1,consecutive_inflow_days,money_acceleration,
curve_available,morning_dark_share,afternoon_dark_share,late_dark_share,max_inflow_minute_index,
max_outflow_minute_index,tail_acceleration,max_dark_drawdown,intraday_reversal,price_money_divergence
FROM daily_feature WHERE `+where+` ORDER BY rank_type,code`, args...)
	if err != nil {
		return nil, set, err
	}
	defer rows.Close()
	result := make([]repository.DailyFeature, 0)
	for rows.Next() {
		var item repository.DailyFeature
		var rankTypeValue string
		var turnover5, turnover10, turnover20, turnover60 sql.NullFloat64
		var dark5, dark10, dark20, dark60 sql.NullFloat64
		var curveAvailable, reversal, divergence int
		if err := rows.Scan(&item.RevisionID, &item.TradeDate, &rankTypeValue, &item.Market,
			&item.Code, &item.Name, &item.PrimaryIndustryCode, &item.SignedDarkActivity,
			&item.CapitalIntensity, &item.ControlCoefficient, &item.RankPercentile,
			&item.TurnoverPercentile, &item.DarkMoneyPercentile, &turnover5, &turnover10,
			&turnover20, &turnover60, &dark5, &dark10, &dark20, &dark60,
			&item.RankChange1, &item.ConsecutiveInflowDays, &item.MoneyAcceleration,
			&curveAvailable, &item.MorningDarkShare, &item.AfternoonDarkShare,
			&item.LateDarkShare, &item.MaxInflowMinuteIndex, &item.MaxOutflowMinuteIndex,
			&item.TailAcceleration, &item.MaxDarkDrawdown, &reversal, &divergence); err != nil {
			return nil, set, err
		}
		item.RankType = graymarket.RankType(rankTypeValue)
		item.SelfTurnoverPercentile5 = nullableFloat(turnover5)
		item.SelfTurnoverPercentile10 = nullableFloat(turnover10)
		item.SelfTurnoverPercentile20 = nullableFloat(turnover20)
		item.SelfTurnoverPercentile60 = nullableFloat(turnover60)
		item.SelfDarkMoneyPercentile5 = nullableFloat(dark5)
		item.SelfDarkMoneyPercentile10 = nullableFloat(dark10)
		item.SelfDarkMoneyPercentile20 = nullableFloat(dark20)
		item.SelfDarkMoneyPercentile60 = nullableFloat(dark60)
		item.CurveAvailable = curveAvailable != 0
		item.IntradayReversal = reversal != 0
		item.PriceMoneyDivergence = divergence != 0
		result = append(result, item)
	}
	return result, set, rows.Err()
}

func (s *Store) FutureReturnLabels(ctx context.Context, tradeDate, revisionID, targetRevisionID string, horizon int) ([]repository.FutureReturnLabel, error) {
	return s.futureReturnLabels(ctx, tradeDate, revisionID, targetRevisionID, horizon, "", true)
}

// FutureReturnLabelsByStatus is the explicit read path for quarantined
// labels and for tooling that inspects maturity. Normal callers and HTTP use
// FutureReturnLabelsByStatus with a concrete status. Passing an empty status
// returns every row, including legacy_unqualified evidence.
func (s *Store) FutureReturnLabelsByStatus(ctx context.Context, tradeDate, revisionID, targetRevisionID string, horizon int, status string) ([]repository.FutureReturnLabel, error) {
	if status != "" {
		if err := validateLabelStatus(status); err != nil {
			return nil, err
		}
		if status == labelStatusLegacyUnqualified {
			return s.futureReturnLabels(ctx, tradeDate, revisionID, targetRevisionID,
				horizon, status, false)
		}
	}
	reader, err := s.readDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer reader.Rollback()
	if revisionID == "" {
		if err := reader.QueryRowContext(ctx, `SELECT revision_id FROM daily_archive_current WHERE trade_date=?`, tradeDate).Scan(&revisionID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return []repository.FutureReturnLabel{}, nil
			}
			return nil, err
		}
	}
	result, err := loadFutureReturnLabels(ctx, reader, tradeDate, revisionID,
		targetRevisionID, horizon, status, false)
	if err != nil || status != "" {
		return result, err
	}
	legacy, err := loadFutureReturnLabels(ctx, reader, tradeDate, revisionID,
		targetRevisionID, horizon, labelStatusLegacyUnqualified, false)
	if err != nil {
		return nil, err
	}
	result = append(result, legacy...)
	sort.Slice(result, func(i, j int) bool {
		if result[i].Horizon != result[j].Horizon {
			return result[i].Horizon < result[j].Horizon
		}
		if result[i].RankType != result[j].RankType {
			return result[i].RankType < result[j].RankType
		}
		return result[i].Code < result[j].Code
	})
	return result, nil
}

func (s *Store) futureReturnLabels(ctx context.Context, tradeDate, revisionID, targetRevisionID string, horizon int, status string, excludeLegacy bool) ([]repository.FutureReturnLabel, error) {
	reader, err := s.readDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer reader.Rollback()
	return loadFutureReturnLabels(ctx, reader, tradeDate, revisionID, targetRevisionID,
		horizon, status, excludeLegacy)
}

func loadFutureReturnLabels(ctx context.Context, reader *sql.Tx, tradeDate, revisionID, targetRevisionID string, horizon int, status string, excludeLegacy bool) ([]repository.FutureReturnLabel, error) {
	if revisionID == "" {
		if err := reader.QueryRowContext(ctx, `SELECT revision_id FROM daily_archive_current WHERE trade_date=?`, tradeDate).Scan(&revisionID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return []repository.FutureReturnLabel{}, nil
			}
			return nil, err
		}
	}
	where := "label.signal_revision_id=?"
	args := []any{revisionID}
	if horizon > 0 {
		where += " AND label.horizon=?"
		args = append(args, horizon)
	}
	if status != "" {
		where += " AND label.label_status=?"
		args = append(args, status)
	} else if excludeLegacy {
		where += " AND label.label_status<>?"
		args = append(args, labelStatusLegacyUnqualified)
	}
	// Superseded targets disappear immediately. Current sealed targets are
	// checked against a fresh content hash below so a dirty rerun cannot
	// masquerade as the prior revision. Unsealed rows carry no revision and
	// remain explicitly diagnostic.
	join := `LEFT JOIN daily_archive_current AS target_current
  ON target_current.trade_date=label.target_date
 AND target_current.revision_id=label.target_revision_id`
	if targetRevisionID != "" {
		join = ""
		where += " AND label.target_revision_id=?"
		args = append(args, targetRevisionID)
	} else {
		where += " AND ((label.target_revision_id='' AND label.label_status=?) OR target_current.revision_id IS NOT NULL)"
		args = append(args, analyticsUnsealedTargetStatus)
	}
	table := "future_return_label"
	allowUnsealed := true
	if status == labelStatusLegacyUnqualified {
		table = "future_return_label_legacy"
		allowUnsealed = false
		join = ""
		where = "label.signal_revision_id=?"
		args = []any{revisionID}
		if horizon > 0 {
			where += " AND label.horizon=?"
			args = append(args, horizon)
		}
		where += " AND label.label_status=?"
		args = append(args, status)
		if targetRevisionID != "" {
			where += " AND label.target_revision_id=?"
			args = append(args, targetRevisionID)
		}
	}
	rows, err := reader.QueryContext(ctx, `SELECT label.signal_revision_id,label.target_revision_id,
label.signal_date,label.target_date,label.horizon,label.rank_type,label.market,label.code,
label.return_rate,label.relative_industry_return,label.max_favorable_return,
label.max_adverse_return,label.label_version,label.generated_at,
label.label_status,label.path_close_days
FROM `+table+` AS label
`+join+`
WHERE `+where+
		` ORDER BY label.horizon,label.rank_type,label.code`, args...)
	if err != nil {
		return nil, err
	}
	result := make([]repository.FutureReturnLabel, 0)
	for rows.Next() {
		var item repository.FutureReturnLabel
		var rankTypeValue, generatedAt string
		var relative sql.NullFloat64
		if err := rows.Scan(&item.SignalRevisionID, &item.TargetRevisionID, &item.SignalDate,
			&item.TargetDate, &item.Horizon, &rankTypeValue, &item.Market, &item.Code,
			&item.ReturnRate, &relative, &item.MaxFavorableReturn, &item.MaxAdverseReturn,
			&item.LabelVersion, &generatedAt, &item.LabelStatus, &item.PathCloseDays); err != nil {
			return nil, err
		}
		item.RankType = graymarket.RankType(rankTypeValue)
		item.RelativeIndustryReturn = nullableFloat(relative)
		item.GeneratedAt, err = time.Parse(timestampLayout, generatedAt)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	filtered := result[:0]
	trustedTargets := make(map[string]bool)
	for _, item := range result {
		if item.TargetRevisionID == "" && allowUnsealed {
			filtered = append(filtered, item)
			continue
		}
		if item.LabelStatus == labelStatusLegacyUnqualified && allowUnsealed {
			filtered = append(filtered, item)
			continue
		}
		if targetRevisionID == "" {
			if trusted, ok := trustedTargets[item.TargetRevisionID]; ok {
				if trusted {
					filtered = append(filtered, item)
				}
				continue
			}
			var revision repository.ArchiveRevision
			if err := reader.QueryRowContext(ctx, `SELECT revision_id,trade_date,
revision_no,coalesce(previous_revision_id,''),content_sha256,created_at
FROM daily_archive_revision WHERE revision_id=?`, item.TargetRevisionID).
				Scan(&revision.RevisionID, &revision.TradeDate, &revision.RevisionNo,
					&revision.PreviousRevision, &revision.ContentSHA256,
					new(string)); err != nil {
				return nil, err
			}
			trusted, err := revisionBacksCurrentRaw(ctx, reader, revisionRef{ArchiveRevision: revision})
			if err != nil {
				return nil, err
			}
			trustedTargets[item.TargetRevisionID] = trusted
			if trusted {
				filtered = append(filtered, item)
			}
		} else {
			filtered = append(filtered, item)
		}
	}
	result = filtered
	return result, nil
}

func loadCurrentRevisionRefs(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, throughDate string, limit int) ([]revisionRef, error) {
	rows, err := queryer.QueryContext(ctx, `SELECT revision.revision_id,revision.trade_date,
revision.revision_no,coalesce(revision.previous_revision_id,''),revision.content_sha256,revision.created_at
FROM daily_archive_current AS current
JOIN daily_archive_revision AS revision ON revision.revision_id=current.revision_id
WHERE current.trade_date<=? ORDER BY current.trade_date DESC LIMIT ?`, throughDate, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]revisionRef, 0)
	for rows.Next() {
		var ref revisionRef
		var createdAt string
		if err := rows.Scan(&ref.RevisionID, &ref.TradeDate, &ref.RevisionNo,
			&ref.PreviousRevision, &ref.ContentSHA256, &createdAt); err != nil {
			return nil, err
		}
		ref.CreatedAt, err = time.Parse(timestampLayout, createdAt)
		if err != nil {
			return nil, err
		}
		result = append(result, ref)
	}
	return result, rows.Err()
}

func loadArchiveRecordMap(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, tradeDate string) (map[featureKey]graymarket.RankRecord, error) {
	// Suspended/abnormal securities remain in the daily identity snapshot, but
	// without a usable daily bar they must not enter derived features.
	rows, err := queryer.QueryContext(ctx, `SELECT `+recordColumns+`
FROM rank_snapshot WHERE trade_date=? AND snapshot_kind='daily_close'
AND (rank_type!='stock' OR quote_available=1)`, tradeDate)
	if err != nil {
		return nil, err
	}
	records, err := scanRecords(rows)
	if err != nil {
		return nil, err
	}
	result := make(map[featureKey]graymarket.RankRecord, len(records))
	for _, record := range records {
		result[featureKey{rankType: record.RankType, market: record.Market, code: record.Code}] = record
	}
	return result, nil
}

func loadArchiveHistoryMap(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, tradeDate string) (map[featureKey]historicalRecord, error) {
	rows, err := queryer.QueryContext(ctx, `SELECT rank_type,market,code,rank,turnover,dark_money,main_money_inflow
FROM rank_snapshot WHERE trade_date=? AND snapshot_kind='daily_close'
AND (rank_type!='stock' OR quote_available=1)`, tradeDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[featureKey]historicalRecord)
	for rows.Next() {
		var rankTypeValue, code string
		var market int64
		var item historicalRecord
		if err := rows.Scan(&rankTypeValue, &market, &code, &item.rank, &item.turnover,
			&item.darkMoney, &item.mainMoneyInflow); err != nil {
			return nil, err
		}
		result[featureKey{rankType: graymarket.RankType(rankTypeValue), market: market, code: code}] = item
	}
	return result, rows.Err()
}

func loadPrimaryIndustries(ctx context.Context, tx *sql.Tx, asOf string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `WITH selected_baseline AS (
    SELECT max(baseline_date) AS baseline_date FROM stock_board_relation_baseline WHERE baseline_date<=?
), events AS (
    SELECT baseline_date AS effective_date,'added' AS change_type,stock_code,board_code,source_order,detected_at
    FROM stock_board_relation_baseline
    WHERE baseline_date=(SELECT baseline_date FROM selected_baseline) AND board_type='industry'
    UNION ALL
    SELECT effective_date,change_type,stock_code,board_code,source_order,detected_at
    FROM stock_board_relation_change
    WHERE effective_date>=(SELECT baseline_date FROM selected_baseline)
      AND effective_date<=? AND board_type='industry'
), latest AS (
    SELECT *,row_number() OVER (
        PARTITION BY stock_code,board_code
        ORDER BY effective_date DESC,detected_at DESC
    ) AS event_rank
    FROM events
), active AS (
    SELECT stock_code,board_code,source_order,row_number() OVER (
        PARTITION BY stock_code ORDER BY source_order,board_code
    ) AS source_rank
    FROM latest WHERE event_rank=1 AND change_type='added'
)
SELECT stock_code,board_code FROM active WHERE source_rank=1 ORDER BY stock_code`, asOf, asOf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]string)
	for rows.Next() {
		var stockCode, boardCode string
		if err := rows.Scan(&stockCode, &boardCode); err != nil {
			return nil, err
		}
		result[stockCode] = boardCode
	}
	return result, rows.Err()
}

func loadArchiveCurves(ctx context.Context, tx *sql.Tx, tradeDate string) (map[featureKey]curveValues, error) {
	result := make(map[featureKey]curveValues)
	// Filter on money_available: kline backfill inserts placeholder rows with
	// dark_money=0 for minutes without money data, and counting them as real
	// observations fabricates drawdowns and sign reversals in the derived
	// features. deriveCurve treats the resulting short curves (len != 48) as
	// unavailable, which is the honest answer.
	rows, err := tx.QueryContext(ctx, `SELECT rank_type,market,code,dark_money
FROM board_money_5m WHERE trade_date=? AND money_available=1 ORDER BY rank_type,market,code,snapshot_at`, tradeDate)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var rankTypeValue, code string
		var market, darkMoney int64
		if err := rows.Scan(&rankTypeValue, &market, &code, &darkMoney); err != nil {
			rows.Close()
			return nil, err
		}
		key := featureKey{rankType: graymarket.RankType(rankTypeValue), market: market, code: code}
		curve, exists := result[key]
		if !exists {
			curve.dark = make([]int64, 0, 48)
		}
		curve.dark = append(curve.dark, darkMoney)
		result[key] = curve
	}
	// A truncated iteration would leave curves shorter than 48 points and
	// silently mark every feature as curve-unavailable.
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT market,code,dark_money
FROM stock_research_5m WHERE trade_date=? AND money_available=1 ORDER BY market,code,minute_index`, tradeDate)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var code string
		var market, darkMoney int64
		if err := rows.Scan(&market, &code, &darkMoney); err != nil {
			rows.Close()
			return nil, err
		}
		key := featureKey{rankType: graymarket.RankStock, market: market, code: code}
		curve, exists := result[key]
		if !exists {
			curve.dark = make([]int64, 0, 48)
		}
		curve.dark = append(curve.dark, darkMoney)
		result[key] = curve
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return result, nil
}

func deriveCurve(values curveValues) derivedCurve {
	result := derivedCurve{maxInflowIndex: -1, maxOutflowIndex: -1}
	if len(values.dark) != 48 {
		return result
	}
	result.available = true
	final := values.dark[47]
	if final != 0 {
		result.morningShare = float64(values.dark[23]) / float64(final)
		result.afternoonShare = float64(values.dark[41]-values.dark[23]) / float64(final)
		result.lateShare = float64(values.dark[47]-values.dark[41]) / float64(final)
	}
	deltas := make([]int64, 48)
	var previous, peak int64
	var previousSign int
	maxInflow, maxOutflow := int64(math.MinInt64), int64(math.MaxInt64)
	for index, value := range values.dark {
		delta := value - previous
		deltas[index] = delta
		if delta > maxInflow {
			maxInflow, result.maxInflowIndex = delta, index
		}
		if delta < maxOutflow {
			maxOutflow, result.maxOutflowIndex = delta, index
		}
		if index == 0 || value > peak {
			peak = value
		}
		if drawdown := value - peak; drawdown < result.maxDrawdown {
			result.maxDrawdown = drawdown
		}
		sign := signInt64(value)
		if sign != 0 {
			if previousSign != 0 && sign != previousSign {
				result.reversal = true
			}
			previousSign = sign
		}
		previous = value
	}
	result.tailAcceleration = deltas[47] - deltas[46]
	return result
}

func percentileSorted(value float64, sortedValues []float64) float64 {
	n := len(sortedValues)
	if n == 0 {
		return 0
	}
	less := sort.SearchFloat64s(sortedValues, value)
	upper := sort.Search(n-less, func(i int) bool { return sortedValues[less+i] > value })
	return (float64(less) + float64(upper)/2) / float64(n)
}

func percentile(value float64, values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	less, equal := 0, 0
	for _, candidate := range values {
		if candidate < value {
			less++
		} else if candidate == value {
			equal++
		}
	}
	return (float64(less) + float64(equal)/2) / float64(len(values))
}

func historicalPercentile(history []map[featureKey]historicalRecord, chain int, key featureKey, window int, value func(historicalRecord) float64) any {
	if chain < window || len(history) < window {
		return nil
	}
	values := make([]float64, 0, window)
	for _, records := range history[:window] {
		if record, ok := records[key]; ok {
			values = append(values, value(record))
		}
	}
	if len(values) < window {
		return nil
	}
	result := percentile(values[0], values)
	return result
}

func signInt64(value int64) int {
	switch {
	case value < 0:
		return -1
	case value > 0:
		return 1
	default:
		return 0
	}
}

func nullableFloat(value sql.NullFloat64) *float64 {
	if !value.Valid {
		return nil
	}
	result := value.Float64
	return &result
}

func rebuildFutureLabels(ctx context.Context, tx *sql.Tx, calendar *tradingcalendar.Calendar, changedDate, throughDate string) error {
	refs, err := loadAllCurrentRevisionRefs(ctx, tx)
	if err != nil {
		return err
	}
	changedIndex := -1
	for index, ref := range refs {
		if ref.TradeDate == changedDate {
			changedIndex = index
			break
		}
	}
	if changedIndex < 0 {
		return nil
	}
	throughIndex := changedIndex
	for index := changedIndex + 1; index < len(refs) && refs[index].TradeDate <= throughDate; index++ {
		throughIndex = index
	}
	// A changed date affects every earlier signal whose calendar target sits
	// at or after it (path extremes and window features change).
	start := changedIndex
	for index := changedIndex - 1; index >= 0; index-- {
		distance, ok := tradingDaysBetween(calendar, refs[index].TradeDate, changedDate)
		if !ok || distance > maxLabelHorizon {
			break
		}
		start = index
	}
	recordCache := make(map[string]map[featureKey]float64)
	targetTrust := make(map[string]bool)
	loadRecords := func(tradeDate string) (map[featureKey]float64, error) {
		if records, ok := recordCache[tradeDate]; ok {
			return records, nil
		}
		records, err := loadArchiveCloseMap(ctx, tx, tradeDate)
		if err == nil {
			recordCache[tradeDate] = records
		}
		return records, err
	}
	targetDailyExists := func(tradeDate string) (bool, error) {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rank_snapshot
WHERE trade_date=? AND snapshot_kind='daily_close')`, tradeDate).Scan(&exists)
		return exists == 1, err
	}
	// Relative-industry returns need an industry close per stock. Index each
	// day's industry closes by code once; scanning the full close map per
	// stock (5000 stocks x 5 horizons x 21 days x ~5500 map entries) made the
	// sealing transaction hold the single write connection for minutes.
	industryCloseCache := make(map[string]map[string]float64)
	industryCloseFor := func(tradeDate string, records map[featureKey]float64) map[string]float64 {
		if index, ok := industryCloseCache[tradeDate]; ok {
			return index
		}
		index := make(map[string]float64, 128)
		for key, closePrice := range records {
			if key.rankType == graymarket.RankIndustry {
				index[key.code] = closePrice
			}
		}
		industryCloseCache[tradeDate] = index
		return index
	}
	generatedAt := formatTimestamp(time.Now())
	statement, err := tx.PrepareContext(ctx, `INSERT INTO future_return_label
(signal_revision_id,target_revision_id,signal_date,target_date,horizon,rank_type,market,code,
return_rate,relative_industry_return,max_favorable_return,max_adverse_return,label_version,generated_at,
label_status,path_close_days)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(signal_revision_id,target_revision_id,horizon,rank_type,market,code) DO UPDATE SET
target_date=excluded.target_date,
return_rate=excluded.return_rate,relative_industry_return=excluded.relative_industry_return,
max_favorable_return=excluded.max_favorable_return,max_adverse_return=excluded.max_adverse_return,
label_version=excluded.label_version,generated_at=excluded.generated_at,
label_status=excluded.label_status,path_close_days=excluded.path_close_days`)
	if err != nil {
		return err
	}
	defer statement.Close()
	for signalIndex := start; signalIndex <= throughIndex; signalIndex++ {
		signalRef := refs[signalIndex]
		signalRecords, err := loadRecords(signalRef.TradeDate)
		if err != nil {
			return err
		}
		industries, err := loadFeatureIndustries(ctx, tx, signalRef.RevisionID)
		if err != nil {
			return err
		}
		for _, horizon := range labelHorizons {
			// Inserting a missing date moves the target of an existing horizon.
			// Remove the old mapping even when its target revision still exists.
			if _, err := tx.ExecContext(ctx, `DELETE FROM future_return_label
WHERE signal_revision_id=? AND horizon=? AND label_status<>?`,
				signalRef.RevisionID, horizon, labelStatusLegacyUnqualified); err != nil {
				return err
			}
			// Horizon targets are the n-th exchange trading day after the
			// signal date. Counting archived refs instead made one missing
			// five-minute archive silently re-map "next day" onto a later
			// date. The exact calendar target is still used when it has no
			// sealed archive yet: unsealed daily closes yield a provisional
			// label marked as such, instead of silently shifting the target.
			targetDate, ok := nthTradingDayAfter(calendar, signalRef.TradeDate, horizon)
			if !ok {
				continue
			}
			targetIndex := -1
			for index := signalIndex + 1; index < len(refs); index++ {
				if refs[index].TradeDate == targetDate {
					targetIndex = index
					break
				}
				if refs[index].TradeDate > targetDate {
					break
				}
			}
			// A raw rerun leaves the previous current pointer in place until
			// the new seal completes. Treat that revision as dirty unless both
			// the manifest and content hash prove the exact bytes are sealed.
			if targetIndex >= 0 {
				trusted, checked := targetTrust[refs[targetIndex].RevisionID]
				if !checked {
					trusted, err = revisionBacksCurrentRaw(ctx, tx, refs[targetIndex])
					if err != nil {
						return err
					}
					targetTrust[refs[targetIndex].RevisionID] = trusted
				}
				if !trusted {
					targetIndex = -1
				}
			}
			targetRevisionID := ""
			targetStatus := analyticsUnsealedTargetStatus
			var targetRecords map[featureKey]float64
			path := make([]map[featureKey]float64, 0, horizon)
			if targetIndex < 0 {
				// No trustworthy current archive for the target day. A day
				// with daily closes is addressable in two valid states: it was
				// never sealed (manifest incomplete), or its current seal was
				// invalidated by a newer raw generation whose minute archive
				// has not finished. Missing manifests still cannot qualify.
				var manifestStatus string
				if err := tx.QueryRowContext(ctx, `SELECT status FROM daily_archive_manifest WHERE trade_date=?`, targetDate).Scan(&manifestStatus); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						continue
					}
					return err
				}
				if manifestStatus != archiveManifestPending &&
					manifestStatus != archiveManifestCompleted {
					continue
				}
				dailyExists, err := targetDailyExists(targetDate)
				if err != nil {
					return err
				}
				if !dailyExists {
					continue
				}
				// Read every raw close on the exact target date. An unsealed
				// day has no path-completeness claim, so only endpoint return
				// is populated; max favorable/adverse remain explicitly zero.
				records, err := loadRecords(targetDate)
				if err != nil {
					return err
				}
				if len(records) == 0 {
					continue
				}
				targetRecords = records
			} else {
				targetRevisionID = refs[targetIndex].RevisionID
				targetStatus = analyticsLabelStatus
				records, err := loadRecords(targetDate)
				if err != nil {
					return err
				}
				targetRecords = records
				// Walk the exact calendar days, not only archived refs.
				currentDate := signalRef.TradeDate
				for pathStep := 0; pathStep < horizon; pathStep++ {
					nextDate, ok := nextTradingDayAfter(calendar, currentDate)
					if !ok {
						return fmt.Errorf("calendar coverage lost while building %s horizon %d", signalRef.TradeDate, horizon)
					}
					currentDate = nextDate
					records, err := loadRecords(currentDate)
					if err != nil {
						return err
					}
					if len(records) != 0 {
						path = append(path, records)
					}
				}
			}
			for key, signalClose := range signalRecords {
				targetClose, ok := targetRecords[key]
				if !ok || signalClose <= 0 || targetClose <= 0 {
					continue
				}
				returnRate := targetClose/signalClose - 1
				maxFavorable, maxAdverse := 0.0, 0.0
				pathCloseDays := 0
				for _, pathRecords := range path {
					if pointClose, exists := pathRecords[key]; exists && pointClose > 0 {
						pathCloseDays++
						value := pointClose/signalClose - 1
						maxFavorable = max(maxFavorable, value)
						maxAdverse = min(maxAdverse, value)
					}
				}
				var relative any
				if key.rankType == graymarket.RankStock {
					if industryCode := industries[key.code]; industryCode != "" {
						signalIndustry, signalOK := industryCloseFor(signalRef.TradeDate, signalRecords)[industryCode]
						targetIndustry, targetOK := industryCloseFor(targetDate, targetRecords)[industryCode]
						if signalOK && targetOK && signalIndustry > 0 && targetIndustry > 0 {
							value := returnRate - (targetIndustry/signalIndustry - 1)
							relative = value
						}
					}
				}
				if _, err := statement.ExecContext(ctx, signalRef.RevisionID, targetRevisionID,
					signalRef.TradeDate, targetDate, horizon, string(key.rankType), key.market,
					key.code, returnRate, relative, maxFavorable, maxAdverse, futureLabelVersion,
					generatedAt, targetStatus, pathCloseDays); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// revisionBacksCurrentRaw uses the manifest generation as a cheap dirty stamp.
// Writers that mutate raw archive tables refresh this timestamp, while the
// full content hash remains a seal/rebuild operation.
func revisionBacksCurrentRaw(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, ref revisionRef) (bool, error) {
	var status string
	if err := queryer.QueryRowContext(ctx, `SELECT status FROM daily_archive_manifest WHERE trade_date=?`, ref.TradeDate).
		Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if status != archiveManifestCompleted {
		return false, nil
	}
	var manifestJSON, liveUpdatedAt string
	if err := queryer.QueryRowContext(ctx, `SELECT revision.manifest_json,manifest.updated_at
FROM daily_archive_revision AS revision
JOIN daily_archive_manifest AS manifest ON manifest.trade_date=revision.trade_date
WHERE revision.revision_id=? AND revision.trade_date=?`,
		ref.RevisionID, ref.TradeDate).Scan(&manifestJSON, &liveUpdatedAt); err != nil {
		return false, err
	}
	var sealed repository.DailyArchiveManifest
	if err := json.Unmarshal([]byte(manifestJSON), &sealed); err != nil {
		return false, err
	}
	if sealed.UpdatedAt == nil {
		return false, nil
	}
	return formatTimestamp(*sealed.UpdatedAt) == liveUpdatedAt, nil
}

func loadAllCurrentRevisionRefs(ctx context.Context, tx *sql.Tx) ([]revisionRef, error) {
	rows, err := tx.QueryContext(ctx, `SELECT revision.revision_id,revision.trade_date,
revision.revision_no,coalesce(revision.previous_revision_id,''),revision.content_sha256,revision.created_at
FROM daily_archive_current AS current
JOIN daily_archive_revision AS revision ON revision.revision_id=current.revision_id
ORDER BY current.trade_date`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]revisionRef, 0)
	for rows.Next() {
		var ref revisionRef
		var createdAt string
		if err := rows.Scan(&ref.RevisionID, &ref.TradeDate, &ref.RevisionNo,
			&ref.PreviousRevision, &ref.ContentSHA256, &createdAt); err != nil {
			return nil, err
		}
		ref.CreatedAt, err = time.Parse(timestampLayout, createdAt)
		if err != nil {
			return nil, err
		}
		result = append(result, ref)
	}
	return result, rows.Err()
}

func loadFeatureIndustries(ctx context.Context, tx *sql.Tx, revisionID string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT code,primary_industry_code FROM daily_feature
WHERE revision_id=? AND rank_type='stock' AND primary_industry_code!=''`, revisionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]string)
	for rows.Next() {
		var code, industryCode string
		if err := rows.Scan(&code, &industryCode); err != nil {
			return nil, err
		}
		result[code] = industryCode
	}
	return result, rows.Err()
}

func loadArchiveCloseMap(ctx context.Context, queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, tradeDate string) (map[featureKey]float64, error) {
	rows, err := queryer.QueryContext(ctx, `SELECT rank_type,market,code,close_price
FROM rank_snapshot WHERE trade_date=? AND snapshot_kind='daily_close'
AND (rank_type!='stock' OR quote_available=1)`, tradeDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[featureKey]float64)
	for rows.Next() {
		var rankTypeValue, code string
		var market int64
		var closePrice float64
		if err := rows.Scan(&rankTypeValue, &market, &code, &closePrice); err != nil {
			return nil, err
		}
		result[featureKey{rankType: graymarket.RankType(rankTypeValue), market: market, code: code}] = closePrice
	}
	return result, rows.Err()
}

func migrateAnalytics(store *Store) error {
	var migrated int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='analytics_v1')`).Scan(&migrated); err != nil {
		return err
	}
	if migrated == 1 {
		return nil
	}
	rows, err := store.db.Query(`SELECT current.revision_id
FROM daily_archive_current AS current
LEFT JOIN daily_feature_set AS features ON features.revision_id=current.revision_id
WHERE features.revision_id IS NULL ORDER BY current.trade_date`)
	if err != nil {
		return err
	}
	var revisionIDs []string
	for rows.Next() {
		var revisionID string
		if err := rows.Scan(&revisionID); err != nil {
			rows.Close()
			return err
		}
		revisionIDs = append(revisionIDs, revisionID)
	}
	// The done marker below is permanent; a truncated revision list must fail
	// the migration instead of being recorded as complete.
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, revisionID := range revisionIDs {
		if _, ok := store.analyticsCalendar(); !ok {
			// Leave the marker unset: rebuilding stays pending until a
			// calendar is attached and RebuildCalendarDerivedAnalytics runs.
			return nil
		}
		if err := store.RebuildAnalytics(context.Background(), revisionID); err != nil {
			return err
		}
	}
	now := formatTimestamp(time.Now())
	_, err = store.db.Exec(`INSERT INTO database_maintenance(name,completed_at)
VALUES ('analytics_v1',?) ON CONFLICT(name) DO UPDATE SET completed_at=excluded.completed_at`, now)
	return err
}
