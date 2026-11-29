package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

// analyticsLabelStatus marks every label whose return rates are computed from
// raw unadjusted closes. Until corporate-action data exists in the archive,
// price changes caused by splits and dividends are indistinguishable from
// real losses and gains, so consumers must treat these labels as research
// scaffolding, not training truth.
const (
	analyticsLabelStatus = "unqualified_raw_close"
	// Sealing a date also requires complete five-minute coverage. A target
	// whose daily closes exist but whose archive was never sealed still
	// yields a computable horizon target; its label carries this status and
	// an empty target_revision_id until the day is sealed and the label is
	// rebuilt against a real revision.
	analyticsUnsealedTargetStatus = "unqualified_raw_close_unsealed_target"
)

// WithAnalyticsCalendar attaches the exchange calendar used by analytics.
// It only records the calendar: date-derived features and labels are skipped
// (not computed with weekday fallback) whenever no calendar with valid
// coverage is attached, and the expensive backfill is a separate explicit
// call so startup never triggers a hidden full-database rebuild.
func (s *Store) WithAnalyticsCalendar(calendar *tradingcalendar.Calendar) {
	s.calendar = calendar
}

// RebuildCalendarDerivedAnalytics explicitly rebuilds daily features and
// future labels for every current complete revision covered by the attached
// calendar. It is a no-op when the rebuild marker is already recorded. The
// caller decides when the potentially long backfill runs.
func (s *Store) RebuildCalendarDerivedAnalytics(ctx context.Context) (int, error) {
	done, err := s.migrationPending("analytics_labels_v2_rebuilt")
	if err != nil {
		return 0, err
	}
	if !done {
		return 0, nil
	}
	if _, err := s.requiredAnalyticsCalendar(); err != nil {
		return 0, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT revision_id,trade_date
FROM daily_archive_current ORDER BY trade_date`)
	if err != nil {
		return 0, err
	}
	type currentRevision struct {
		revisionID string
		tradeDate  string
	}
	var revisions []currentRevision
	rebuilt := 0
	allCovered := true
	for rows.Next() {
		var revision currentRevision
		if err := rows.Scan(&revision.revisionID, &revision.tradeDate); err != nil {
			rows.Close()
			return 0, err
		}
		revisions = append(revisions, revision)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, revision := range revisions {
		calendar, ok := s.analyticsCalendar()
		if !ok || !calendar.Covers(revision.tradeDate) {
			// Partial historical rebuild is not a complete migration. Leave
			// the marker unset so a later calendar expansion can finish it.
			allCovered = false
			break
		}
		if err := s.RebuildAnalytics(ctx, revision.revisionID); err != nil {
			return 0, fmt.Errorf("rebuild labels for revision %s: %w", revision.revisionID, err)
		}
		rebuilt++
	}
	if !allCovered {
		return rebuilt, nil
	}
	_, err = s.db.Exec(`INSERT INTO database_maintenance(name,completed_at)
VALUES ('analytics_labels_v2_rebuilt',?) ON CONFLICT(name) DO UPDATE SET completed_at=excluded.completed_at`,
		formatTimestamp(time.Now()))
	return rebuilt, err
}

// analyticsCalendar returns the attached calendar when it has an upper bound.
// Whether a particular archive date is usable is checked with Covers at the
// point of use; calendar expiry today does not invalidate an already covered
// historical date.
func (s *Store) analyticsCalendar() (*tradingcalendar.Calendar, bool) {
	if s.calendar == nil {
		return nil, false
	}
	coverage := s.calendar.Coverage(time.Now())
	if coverage.ValidThrough == "" {
		return nil, false
	}
	return s.calendar, true
}

// requiredAnalyticsCalendar is the explicit-action variant: a caller that
// asks for a rebuild by name gets an error instead of a silent skip when no
// usable calendar is attached.
func (s *Store) requiredAnalyticsCalendar() (*tradingcalendar.Calendar, error) {
	calendar, ok := s.analyticsCalendar()
	if !ok {
		return nil, errors.New("trading calendar is missing or has no coverage; refusing to build calendar-derived analytics")
	}
	return calendar, nil
}

func (s *Store) migrationPending(name string) (bool, error) {
	var done int
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance WHERE name=?)`, name).Scan(&done); err != nil {
		return false, err
	}
	return done == 0, nil
}

// parseTradingDate parses an archived YYYY-MM-DD value. The store only ever
// writes canonical dates, so a parse failure is a corruption signal, not a
// format variation to tolerate.
func parseTradingDate(value string) (time.Time, error) {
	parsed, err := time.ParseInLocation("2006-01-02", value, time.UTC)
	if err != nil || parsed.Format("2006-01-02") != value {
		return time.Time{}, fmt.Errorf("invalid trade date %q", value)
	}
	return parsed, nil
}

func formatTradingDate(value time.Time) string {
	return value.Format("2006-01-02")
}

func mustParseTradingDate(value string) time.Time {
	parsed, err := parseTradingDate(value)
	if err != nil {
		panic(err)
	}
	return parsed
}

// nextTradingDayAfter returns the first exchange trading day strictly after
// the given date. The bounded walk inherits the calendar's own protection
// against corrupted holiday lists.
func nextTradingDayAfter(calendar *tradingcalendar.Calendar, date string) (string, bool) {
	if !calendar.Covers(date) {
		return "", false
	}
	parsed, err := parseTradingDate(date)
	if err != nil {
		return "", false
	}
	day := parsed.AddDate(0, 0, 1)
	for steps := 0; !calendar.IsTradingDay(day) && steps < 60; steps++ {
		if !calendar.Covers(formatTradingDate(day)) {
			return "", false
		}
		day = day.AddDate(0, 0, 1)
	}
	result := formatTradingDate(day)
	// Two failure modes must stay explicit: a corrupted calendar whose
	// holiday walk hit the 60-day bound, and a target beyond the schedule's
	// covered years. Both mean "not computable", never "treat as weekday".
	if !calendar.IsTradingDay(day) || !calendar.Covers(result) {
		return "", false
	}
	return result, true
}

// nthTradingDayAfter returns the date of the n-th exchange trading day after
// the given date, so horizon=1 means the next trading day even when archives
// or weekends sit in between.
func nthTradingDayAfter(calendar *tradingcalendar.Calendar, date string, n int) (string, bool) {
	if n < 1 {
		return "", false
	}
	current := date
	for index := 0; index < n; index++ {
		next, ok := nextTradingDayAfter(calendar, current)
		if !ok {
			return "", false
		}
		current = next
	}
	return current, true
}

// tradingDaysBetween counts the exchange trading days in (from, to]. It
// reports ok=false when to is not reachable forward from from.
func tradingDaysBetween(calendar *tradingcalendar.Calendar, from, to string) (int, bool) {
	fromParsed, err := parseTradingDate(from)
	if err != nil {
		return 0, false
	}
	toParsed, err := parseTradingDate(to)
	if err != nil {
		return 0, false
	}
	if !toParsed.After(fromParsed) {
		return 0, false
	}
	if !calendar.Covers(from) || !calendar.Covers(to) {
		return 0, false
	}
	count := 0
	day := fromParsed
	for !day.After(toParsed) {
		day = day.AddDate(0, 0, 1)
		if day.After(toParsed) {
			break
		}
		if !calendar.Covers(formatTradingDate(day)) {
			return 0, false
		}
		if calendar.IsTradingDay(day) {
			count++
		}
	}
	return count, true
}

// calendarChainLength counts how many refs (starting with the newest) sit on
// consecutive exchange trading days. Rolling windows may only span this
// chain: an archived gap means the window is broken, not "one day shorter".
func calendarChainLength(calendar *tradingcalendar.Calendar, refs []revisionRef) int {
	if len(refs) == 0 || !calendar.Covers(refs[0].TradeDate) {
		return 0
	}
	chain := 1
	for index := 1; index < len(refs); index++ {
		if !calendar.Covers(refs[index].TradeDate) {
			break
		}
		expected, ok := previousTradingDayOf(calendar, refs[index-1].TradeDate)
		if !ok || expected != refs[index].TradeDate {
			break
		}
		chain++
	}
	return chain
}

func previousTradingDayOf(calendar *tradingcalendar.Calendar, date string) (string, bool) {
	parsed, err := parseTradingDate(date)
	if err != nil {
		return "", false
	}
	day := parsed.AddDate(0, 0, -1)
	for steps := 0; !calendar.IsTradingDay(day) && steps < 60; steps++ {
		if !calendar.Covers(formatTradingDate(day)) {
			return "", false
		}
		day = day.AddDate(0, 0, -1)
	}
	result := formatTradingDate(day)
	if !calendar.IsTradingDay(day) || !calendar.Covers(result) {
		return "", false
	}
	return result, true
}

// ensureAnalyticsSchema is a placeholder guard so future callers fail fast if
// the label columns are missing on a database that skipped the migration.
func ensureAnalyticsSchema(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT name FROM pragma_table_info('future_return_label')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, required := range []string{"label_status", "path_close_days"} {
		if !columns[required] {
			return fmt.Errorf("future_return_label.%s is missing; run migrateAnalyticsLabelSemantics", required)
		}
	}
	return nil
}
