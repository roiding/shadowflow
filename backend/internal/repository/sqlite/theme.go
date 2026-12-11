package sqlite

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/roiding/shadowflow/internal/limitup"
	"github.com/roiding/shadowflow/internal/thsfocus"
)

func validateThemeWindow(fromDate, asOf, scope string) (time.Time, time.Time, error) {
	from, fromErr := time.ParseInLocation("2006-01-02", fromDate, limitup.Shanghai())
	until, untilErr := time.ParseInLocation("2006-01-02", asOf, limitup.Shanghai())
	if fromErr != nil || untilErr != nil || fromDate != from.Format("2006-01-02") ||
		asOf != until.Format("2006-01-02") || from.After(until) ||
		until.Sub(from) > 365*24*time.Hour || !limitup.ValidScope(scope) {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: invalid theme window", limitup.ErrInvalid)
	}
	return from, until, nil
}

func (store *Store) ReadThemeProfiles(
	ctx context.Context,
	fromDate, asOf, scope string,
	codes []string,
) ([]limitup.ThemeStockProfile, error) {
	if _, _, err := validateThemeWindow(fromDate, asOf, scope); err != nil {
		return nil, err
	}
	return store.readThemeProfiles(ctx, fromDate, asOf, scope, codes)
}

// readThemeProfiles is the shared label-index query. An empty fromDate means
// "from the first archived classification", which is the accumulated view.
func (store *Store) readThemeProfiles(
	ctx context.Context,
	fromDate, asOf, scope string,
	codes []string,
) ([]limitup.ThemeStockProfile, error) {
	until, untilErr := time.ParseInLocation("2006-01-02", asOf, limitup.Shanghai())
	if untilErr != nil || asOf != until.Format("2006-01-02") || !limitup.ValidScope(scope) {
		return nil, fmt.Errorf("%w: invalid theme window", limitup.ErrInvalid)
	}
	unique := make([]string, 0, len(codes))
	seen := make(map[string]struct{}, len(codes))
	for _, code := range codes {
		if !limitup.ValidCode(code) {
			return nil, fmt.Errorf("%w: theme profiles require six-digit codes", limitup.ErrInvalid)
		}
		if _, duplicate := seen[code]; duplicate {
			continue
		}
		seen[code] = struct{}{}
		unique = append(unique, code)
	}
	recentFrom := until.AddDate(0, 0, -59).Format("2006-01-02")
	args := []any{recentFrom, thsfocus.Source, scope}
	dateFilter := " AND trade_date<=?"
	args = append(args, asOf)
	if fromDate != "" {
		dateFilter = " AND trade_date>=? AND trade_date<=?"
		args[len(args)-1] = fromDate
		args = append(args, asOf)
	}
	where := ""
	if len(unique) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(unique)), ",")
		where = " AND stock_code IN (" + placeholders + ")"
		for _, code := range unique {
			args = append(args, code)
		}
	}
	rows, err := store.readDB().QueryContext(ctx, `SELECT stock_code,MAX(stock_name),tab_name,MAX(tab_name),
COUNT(*),SUM(CASE WHEN trade_date>=? THEN 1 ELSE 0 END),MIN(trade_date),MAX(trade_date)
FROM ths_theme_tab_stock
WHERE source=? AND scope=? AND usable=1`+dateFilter+where+`
GROUP BY stock_code,tab_name
ORDER BY stock_code,tab_name,MAX(trade_date) DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type profileBuilder struct {
		profile  limitup.ThemeStockProfile
		nameDate string
	}
	builders := make(map[string]*profileBuilder)
	for rows.Next() {
		var code, name, themeCode, themeName, firstDate, lastDate string
		var occurrences, recentOccurrences int
		if err := rows.Scan(&code, &name, &themeCode, &themeName, &occurrences, &recentOccurrences, &firstDate, &lastDate); err != nil {
			return nil, err
		}
		builder := builders[code]
		if builder == nil {
			builder = &profileBuilder{profile: limitup.ThemeStockProfile{Code: code, Tags: []limitup.ThemeTag{}}}
			builders[code] = builder
		}
		if builder.profile.Name == "" || lastDate > builder.nameDate {
			builder.profile.Name = name
			builder.nameDate = lastDate
		}
		builder.profile.Tags = append(builder.profile.Tags, limitup.ThemeTag{
			Code: themeCode, Name: themeName, Occurrences: occurrences,
			RecentOccurrences: recentOccurrences, FirstDate: firstDate, LastDate: lastDate,
			Source: limitup.ThemeSourceTHS,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	labelArgs := []any{thsfocus.Source, scope}
	labelDateFilter := " AND trade_date<=?"
	labelArgs = append(labelArgs, asOf)
	if fromDate != "" {
		labelDateFilter = " AND trade_date>=? AND trade_date<=?"
		labelArgs[len(labelArgs)-1] = fromDate
		labelArgs = append(labelArgs, asOf)
	}
	labelWhere := ""
	if len(unique) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(unique)), ",")
		labelWhere = " AND stock_code IN (" + placeholders + ")"
		for _, code := range unique {
			labelArgs = append(labelArgs, code)
		}
	}
	labelRows, err := store.readDB().QueryContext(ctx, `SELECT stock_code,COUNT(DISTINCT trade_date)
FROM ths_theme_tab_stock
WHERE source=? AND scope=? AND usable=1`+labelDateFilter+labelWhere+`
GROUP BY stock_code`, labelArgs...)
	if err != nil {
		return nil, err
	}
	labelDays := make(map[string]int, len(builders))
	for labelRows.Next() {
		var code string
		var days int
		if err := labelRows.Scan(&code, &days); err != nil {
			labelRows.Close()
			return nil, err
		}
		labelDays[code] = days
	}
	if err := labelRows.Err(); err != nil {
		labelRows.Close()
		return nil, err
	}
	if err := labelRows.Close(); err != nil {
		return nil, err
	}
	result := make([]limitup.ThemeStockProfile, 0, len(builders))
	for code, builder := range builders {
		builder.profile.LabelDays = labelDays[code]
		sort.SliceStable(builder.profile.Tags, func(left, right int) bool {
			if builder.profile.Tags[left].Occurrences != builder.profile.Tags[right].Occurrences {
				return builder.profile.Tags[left].Occurrences > builder.profile.Tags[right].Occurrences
			}
			if builder.profile.Tags[left].LastDate != builder.profile.Tags[right].LastDate {
				return builder.profile.Tags[left].LastDate > builder.profile.Tags[right].LastDate
			}
			return builder.profile.Tags[left].Code < builder.profile.Tags[right].Code
		})
		result = append(result, builder.profile)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Code < result[right].Code })
	return result, nil
}

func (store *Store) ReadThemeCooccurrences(
	ctx context.Context,
	fromDate, asOf, scope, code string,
) ([]limitup.ThemeCooccurrence, error) {
	if !limitup.ValidCode(code) {
		return nil, fmt.Errorf("%w: theme cooccurrence requires a six-digit code", limitup.ErrInvalid)
	}
	if _, _, err := validateThemeWindow(fromDate, asOf, scope); err != nil {
		return nil, err
	}
	rows, err := store.readDB().QueryContext(ctx, `SELECT c.trade_date,c.tab_name,c.tab_name,
p.stock_code,p.stock_name
FROM ths_theme_tab_stock c
JOIN ths_theme_tab_stock p
  ON p.source=c.source AND p.scope=c.scope AND p.trade_date=c.trade_date AND p.tab_name=c.tab_name
WHERE c.source=? AND c.scope=? AND c.stock_code=? AND c.trade_date>=? AND c.trade_date<=?
  AND c.usable=1 AND p.usable=1
  AND p.stock_code<>?
ORDER BY c.trade_date DESC,c.tab_name,p.stock_code`, thsfocus.Source, scope, code, fromDate, asOf, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]limitup.ThemeCooccurrence, 0)
	for rows.Next() {
		var item limitup.ThemeCooccurrence
		if err := rows.Scan(&item.TradeDate, &item.ThemeCode, &item.ThemeName, &item.PeerCode, &item.PeerName); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

var _ limitup.ThemeReader = (*Store)(nil)

// ReadAccumulatedThemeProfiles returns the accumulated THS limit-up chart
// label index up to asOf without a lookback cap. The 365-day event window
// must not silently remove labels that were first observed earlier; callers
// receive the real observation window so they can present "labels observed
// so far" instead of pretending this is a full-market membership list.
func (store *Store) ReadAccumulatedThemeProfiles(
	ctx context.Context,
	asOf, scope string,
	codes []string,
) ([]limitup.ThemeStockProfile, limitup.ThemeCoverage, error) {
	until, err := time.ParseInLocation("2006-01-02", asOf, limitup.Shanghai())
	if err != nil || asOf != until.Format("2006-01-02") || !limitup.ValidScope(scope) {
		return nil, limitup.ThemeCoverage{}, fmt.Errorf("%w: invalid accumulated theme window", limitup.ErrInvalid)
	}
	profiles, err := store.readThemeProfiles(ctx, "", asOf, scope, codes)
	if err != nil {
		return nil, limitup.ThemeCoverage{}, err
	}
	coverage := limitup.ThemeCoverage{AsOf: asOf}
	var firstDate any
	if err := store.readDB().QueryRowContext(ctx,
		`SELECT MIN(trade_date),COUNT(DISTINCT stock_code) FROM ths_theme_tab_stock
		 WHERE source=? AND scope=? AND usable=1 AND trade_date<=?`,
		thsfocus.Source, scope, asOf).Scan(&firstDate, &coverage.StockCount); err != nil {
		return nil, limitup.ThemeCoverage{}, err
	}
	if date, ok := firstDate.(string); ok {
		coverage.FirstDate = date
	}
	return profiles, coverage, nil
}

// ReadThemeDayMembership returns, per explicit theme, the stock codes that
// the archive actually classified under that theme on each day. Co-seal
// evidence must use the per-day record: today's accumulated index must never
// be projected back onto history.
func (store *Store) ReadThemeDayMembership(
	ctx context.Context,
	fromDate, asOf, scope string,
	themeCodes []string,
) (map[string]map[string][]string, error) {
	if _, _, err := validateThemeWindow(fromDate, asOf, scope); err != nil {
		return nil, err
	}
	result := make(map[string]map[string][]string, len(themeCodes))
	unique := make([]string, 0, len(themeCodes))
	seen := make(map[string]struct{}, len(themeCodes))
	for _, theme := range themeCodes {
		if theme == "" {
			return nil, fmt.Errorf("%w: theme day membership requires explicit theme codes", limitup.ErrInvalid)
		}
		if _, duplicate := seen[theme]; duplicate {
			continue
		}
		seen[theme] = struct{}{}
		unique = append(unique, theme)
	}
	if len(unique) == 0 {
		return result, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(unique)), ",")
	query := `SELECT tab_name,trade_date,stock_code FROM ths_theme_tab_stock
WHERE source=? AND scope=? AND usable=1 AND trade_date>=? AND trade_date<=?
  AND tab_name IN (` + placeholders + `)
ORDER BY tab_name,trade_date,stock_code`
	args := []any{thsfocus.Source, scope, fromDate, asOf}
	for _, theme := range unique {
		args = append(args, theme)
	}
	rows, err := store.readDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var theme, date, code string
		if err := rows.Scan(&theme, &date, &code); err != nil {
			return nil, err
		}
		if result[theme] == nil {
			result[theme] = make(map[string][]string)
		}
		result[theme][date] = append(result[theme][date], code)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

var (
	_ limitup.ThemeAccumulatedReader   = (*Store)(nil)
	_ limitup.ThemeDayMembershipReader = (*Store)(nil)
)
