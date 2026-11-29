package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

func TestFutureLabelHorizonsFollowExchangeCalendar(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	completeArchiveFixture(t, store, "2026-09-07", 1, true)
	completeArchiveFixture(t, store, "2026-09-08", 1, true)
	completeArchiveFixture(t, store, "2026-09-10", 1, true)

	horizon1, err := store.FutureReturnLabels(ctx, "2026-09-07", "", "", 1)
	if err != nil || len(horizon1) == 0 {
		t.Fatalf("horizon 1 label missing: %v %v", horizon1, err)
	}
	for _, label := range horizon1 {
		if label.TargetDate != "2026-09-08" || label.TargetRevisionID != "fixture-2026-09-08" || label.PathCloseDays != 1 {
			t.Fatalf("unexpected horizon 1 target: %+v", label)
		}
	}
	horizon3, err := store.FutureReturnLabels(ctx, "2026-09-07", "", "", 3)
	if err != nil || len(horizon3) == 0 {
		t.Fatalf("horizon 3 label missing: %v %v", horizon3, err)
	}
	for _, label := range horizon3 {
		if label.TargetDate != "2026-09-10" || label.PathCloseDays != 2 {
			t.Fatalf("horizon 3 did not span the archive gap: %+v", label)
		}
		if label.LabelStatus != analyticsLabelStatus {
			t.Fatalf("label is not marked unqualified: %+v", label)
		}
	}
	if horizon5, err := store.FutureReturnLabels(ctx, "2026-09-07", "", "", 5); err != nil || len(horizon5) != 0 {
		t.Fatalf("horizon 5 target has no archive yet: %v %v", horizon5, err)
	}
	// The gap day itself: horizon 1 targets the missing 09-09 archive, so no
	// label may exist at all.
	if labels, err := store.FutureReturnLabels(ctx, "2026-09-08", "", "", 1); err != nil || len(labels) != 0 {
		t.Fatalf("labels emitted against a missing target archive: %v %v", labels, err)
	}
}

func TestUnsealedTargetYieldsProvisionalLabel(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	completeArchiveFixture(t, store, "2026-09-07", 1, true)
	completeArchiveFixture(t, store, "2026-09-08", 1, true)
	snapshot := saveDailyCloseOnlyFixture(t, store, "2026-09-10")
	store.setDirtyDailyForTest(t, snapshot)

	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	calendar, err := store.requiredAnalyticsCalendar()
	if err != nil {
		t.Fatal(err)
	}
	if err := rebuildFutureLabels(ctx, tx, calendar, "2026-09-08", "2026-09-10"); err != nil {
		t.Fatal(err)
	}
	labels, err := loadFutureReturnLabels(ctx, tx, "2026-09-08", "fixture-2026-09-07", "", 3,
		analyticsUnsealedTargetStatus, false)
	if err != nil || len(labels) == 0 {
		t.Fatalf("provisional horizon 3 label missing: %v %v", labels, err)
	}
	for _, label := range labels {
		if label.TargetDate != "2026-09-10" || label.TargetRevisionID != "" ||
			label.LabelStatus != analyticsUnsealedTargetStatus {
			t.Fatalf("unexpected provisional label: %+v", label)
		}
	}
}

func TestHorizonBeyondCalendarCoverageStaysUnavailable(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	calendar, err := tradingcalendar.NewCalendar(nil, nil, "2026-09-08")
	if err != nil {
		t.Fatal(err)
	}
	store.WithAnalyticsCalendar(calendar)
	completeArchiveFixture(t, store, "2026-09-07", 1, true)
	completeArchiveFixture(t, store, "2026-09-08", 1, true)

	if labels, err := store.FutureReturnLabels(ctx, "2026-09-07", "", "", 3); err != nil || len(labels) != 0 {
		t.Fatalf("horizon beyond calendar coverage must not be computed: %v %v", labels, err)
	}
	if labels, err := store.FutureReturnLabels(ctx, "2026-09-07", "", "", 1); err != nil || len(labels) == 0 {
		t.Fatalf("covered horizon missing: %v %v", labels, err)
	}
}

func TestHorizonSkipsExchangeHoliday(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	completeArchiveFixture(t, store, "2026-09-07", 1, false)
	completeArchiveFixture(t, store, "2026-09-08", 1, false)
	completeArchiveFixture(t, store, "2026-09-10", 1, false)
	calendar, err := tradingcalendar.NewCalendar([]string{"2026-09-09"}, nil, "2027-12-31")
	if err != nil {
		t.Fatal(err)
	}
	store.WithAnalyticsCalendar(calendar)
	for _, date := range []string{"2026-09-07", "2026-09-08", "2026-09-10"} {
		if _, err := store.SealArchiveRevision(ctx, date, "seal-"+date); err != nil {
			t.Fatal(err)
		}
	}
	labels, err := store.FutureReturnLabels(ctx, "2026-09-08", "", "", 1)
	if err != nil || len(labels) == 0 {
		t.Fatalf("horizon 1 label missing across holiday: %v %v", labels, err)
	}
	for _, label := range labels {
		if label.TargetDate != "2026-09-10" {
			t.Fatalf("holiday was counted as a trading day: %+v", label)
		}
	}
}

func TestFeatureWindowsBreakOnArchiveGap(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	completeArchiveFixture(t, store, "2026-09-02", 1, true)
	completeArchiveFixture(t, store, "2026-09-03", 1, true)
	completeArchiveFixture(t, store, "2026-09-07", 1, true)

	gapped, set, err := store.DailyFeatures(ctx, "2026-09-07", "", graymarket.RankStock)
	if err != nil || len(gapped) != 1 {
		t.Fatalf("features missing: %v %v", gapped, err)
	}
	if gapped[0].RankChange1 != 0 || gapped[0].ConsecutiveInflowDays != 1 ||
		gapped[0].SelfTurnoverPercentile5 != nil || gapped[0].SelfDarkMoneyPercentile5 != nil {
		t.Fatalf("rolling window ignored the missing trading day: %+v", gapped[0])
	}
	if set.FeatureVersion != dailyFeatureVersion {
		t.Fatalf("unexpected feature version: %+v", set)
	}
	if len(set.CalendarWindow) != maxFeatureHistory ||
		set.CalendarWindow[0] != "2026-09-07" ||
		set.CalendarWindow[1] != "2026-09-04" ||
		set.CalendarWindow[2] != "2026-09-03" {
		t.Fatalf("calendar window did not preserve missing 2026-09-04: %s", fmt.Sprint(set.CalendarWindow))
	}
	// Two consecutive trading days: the streak counts 2 but the five-day
	// percentile still needs five, so it stays unavailable.
	adjacent, _, err := store.DailyFeatures(ctx, "2026-09-03", "", graymarket.RankStock)
	if err != nil || len(adjacent) != 1 {
		t.Fatalf("adjacent features missing: %v %v", adjacent, err)
	}
	if adjacent[0].ConsecutiveInflowDays != 2 || adjacent[0].SelfTurnoverPercentile5 != nil {
		t.Fatalf("unexpected window semantics on the adjacent day: %+v", adjacent[0])
	}
}

func TestCalendarWindowMarksUnsealedTarget(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	completeArchiveFixture(t, store, "2026-09-08", 1, true)
	snapshot := saveDailyCloseOnlyFixture(t, store, "2026-09-09")
	if err := store.SaveStockArchive(t.Context(), "daily-only", snapshot,
		testMoneyPoints(snapshot)); err != nil {
		t.Fatal(err)
	}
	_, set, err := store.DailyFeatures(t.Context(), "2026-09-08", "",
		graymarket.RankStock)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.CalendarWindow) == 0 || set.CalendarWindow[0] != "2026-09-08" ||
		set.CalendarWindow[1] != "2026-09-07" {
		t.Fatalf("calendar window must start at the signal and use real prior trading days: %+v",
			set.CalendarWindow)
	}
}

func TestTargetWithoutCompleteMinutesKeepsExactDateAndRevisionIdentity(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	completeArchiveFixture(t, store, "2026-09-07", 1, true)
	completeArchiveFixture(t, store, "2026-09-08", 1, true)
	snapshot := saveDailyCloseOnlyFixture(t, store, "2026-09-09")
	store.setDirtyDailyForTest(t, snapshot)

	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	calendar, err := store.requiredAnalyticsCalendar()
	if err != nil {
		t.Fatal(err)
	}
	if err := rebuildFutureLabels(ctx, tx, calendar, "2026-09-08", "2026-09-08"); err != nil {
		t.Fatal(err)
	}
	labels, err := loadFutureReturnLabels(ctx, tx, "2026-09-08", "fixture-2026-09-08", "", 1,
		analyticsUnsealedTargetStatus, false)
	if err != nil || len(labels) == 0 {
		t.Fatalf("unsealed next-day diagnostic rows missing: %v %v", labels, err)
	}
	for _, label := range labels {
		if label.TargetDate != "2026-09-09" || label.TargetRevisionID != "" ||
			label.LabelStatus != analyticsUnsealedTargetStatus {
			t.Fatalf("target shifted without a sealed revision: %+v", label)
		}
	}
}

func saveDailyCloseOnlyFixture(t *testing.T, store *Store, tradeDate string) graymarket.RankSnapshot {
	t.Helper()
	location := time.FixedZone("Asia/Shanghai", 8*3600)
	at, err := time.ParseInLocation("2006-01-02 15:04", tradeDate+" 15:00", location)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := graymarket.RankSnapshot{
		TradeDate:  tradeDate,
		SnapshotAt: at,
		RankType:   graymarket.RankStock,
		Records: []graymarket.RankRecord{{
			TradeDate: tradeDate, SnapshotAt: at, RankType: graymarket.RankStock,
			Rank: 1, Market: 0, Code: "000001", Name: "unsealed",
			QuoteAvailable: true, MoneyAvailable: true,
			OpenPrice: 10, HighPrice: 11, LowPrice: 9, ClosePrice: 20,
			PreviousClose: 10, Volume: 48_000, Turnover: 96_000,
			DarkMoney: 100, RegularMoney: 50, MainMoneyInflow: 150, FetchedAt: at,
		}},
	}
	store.setDirtyDailyForTest(t, snapshot)
	return snapshot
}

func TestSealedTargetPathSkipsRawGapWithoutShiftingDate(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	setTestCalendar(t, store)
	completeArchiveFixture(t, store, "2026-09-07", 1, true)
	completeArchiveFixture(t, store, "2026-09-08", 1, true)
	completeArchiveFixture(t, store, "2026-09-10", 1, true)
	completeArchiveFixture(t, store, "2026-09-11", 1, true)

	// 09-09 is a real exchange trading day but has no archived daily close.
	// 09-10 is the exact horizon-3 target for 09-07. Only 09-08 and 09-10
	// contribute to path extremes, and that reduced coverage stays explicit.
	labels, err := store.FutureReturnLabels(ctx, "2026-09-07", "", "", 3)
	if err != nil || len(labels) == 0 {
		t.Fatalf("sealed horizon 3 label missing: %v %v", labels, err)
	}
	for _, label := range labels {
		if label.TargetDate != "2026-09-10" || label.PathCloseDays != 2 {
			t.Fatalf("missing raw path day shifted the target or coverage: %+v", label)
		}
	}
}

func TestLegacyLabelsAreQuarantinedNotDeleted(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	setTestCalendar(t, store)
	completeArchiveFixture(t, store, "2026-09-07", 1, true)
	var revisionID string
	if err := store.db.QueryRow(`SELECT revision_id FROM daily_archive_current WHERE trade_date='2026-09-07'`).
		Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM database_maintenance
WHERE name='analytics_label_semantics_v2'`); err != nil {
		t.Fatal(err)
	}
	// This fixture starts with the new columns already present, modeling an
	// older database whose schema was upgraded by an interrupted deployment.
	// Force the one-time migration path instead of taking the fast no-op.
	if _, err := store.db.Exec(`ALTER TABLE future_return_label
DROP COLUMN label_status`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`ALTER TABLE future_return_label
DROP COLUMN path_close_days`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO future_return_label
(signal_revision_id,target_revision_id,signal_date,target_date,horizon,rank_type,market,code,
return_rate,relative_industry_return,max_favorable_return,max_adverse_return,label_version,generated_at)
VALUES (?,?,?,?,?,?,?,?,?,NULL,?,?,?,?)`,
		revisionID, revisionID, "2026-09-07", "2026-09-07", 20, "stock", 0, "000001",
		-0.5, -0.5, -0.5, "future-returns-v1", formatTimestamp(time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := migrateAnalyticsLabelSemantics(store); err != nil {
		t.Fatal(err)
	}
	// Rebuilding the current signal must not erase the quarantined evidence.
	var signalRevisionID string
	if err := store.db.QueryRow(`SELECT revision_id FROM daily_archive_current
WHERE trade_date='2026-09-07'`).Scan(&signalRevisionID); err != nil {
		t.Fatal(err)
	}
	if err := store.RebuildAnalytics(t.Context(), signalRevisionID); err != nil {
		t.Fatal(err)
	}
	if labels, err := store.FutureReturnLabels(context.Background(), "2026-09-07", "", "", 20); err != nil || len(labels) != 0 {
		t.Fatalf("normal diagnostic read leaked quarantined legacy evidence: %v %v", labels, err)
	}
	if labels, err := store.FutureReturnLabelsByStatus(context.Background(),
		"2026-09-07", "", "", 20, labelStatusLegacyUnqualified); err != nil || len(labels) != 1 {
		t.Fatalf("explicit legacy inspection failed: %v %v", labels, err)
	}
	if labels, err := store.FutureReturnLabelsByStatus(context.Background(),
		"2026-09-07", "", "", 20, ""); err != nil || len(labels) != 1 ||
		labels[0].LabelStatus != labelStatusLegacyUnqualified {
		t.Fatalf("empty-status inspection omitted legacy evidence: %v %v", labels, err)
	}
	var archivedStatus, archivedVersion string
	var archivedRate float64
	if err := store.db.QueryRow(`SELECT label_status,label_version,return_rate
FROM future_return_label_legacy WHERE signal_revision_id=? AND horizon=20`, revisionID).
		Scan(&archivedStatus, &archivedVersion, &archivedRate); err != nil {
		t.Fatalf("legacy evidence was not archived independently: %v", err)
	}
	if archivedStatus != labelStatusLegacyUnqualified || archivedVersion != "future-returns-v1" ||
		archivedRate != -0.5 {
		t.Fatalf("legacy archive changed provenance: %s %s %v", archivedStatus, archivedVersion, archivedRate)
	}
}

func TestAnalyticsCalendarWindowMigrationPreservesLegacyRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-calendar-window.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	revisionID := "legacy-feature"
	if _, err := store.db.Exec(`INSERT INTO daily_archive_revision
(revision_id,trade_date,revision_no,content_sha256,manifest_json,created_at)
VALUES (?,?,?,?,?,?)`, revisionID, "2026-09-04", 1, "hash", "{}",
		formatTimestamp(time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO daily_feature_set
(revision_id,trade_date,feature_version,source_revisions_json,calendar_window_json,generated_at)
VALUES (?,?,?,?,?,?)`, revisionID, "2026-09-04", "legacy", "[]", "[]",
		formatTimestamp(time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`ALTER TABLE daily_feature_set DROP COLUMN calendar_window_json`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM database_maintenance
WHERE name='analytics_calendar_window_v1'`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var window string
	if err := store.db.QueryRow(`SELECT calendar_window_json FROM daily_feature_set
WHERE revision_id=?`, revisionID).Scan(&window); err != nil {
		t.Fatal(err)
	}
	if window != "[]" {
		t.Fatalf("legacy rows must keep an empty window: %q", window)
	}
}

func TestLegacyLabelMigrationCreatesEvidenceTableWithoutOldRows(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.db.Exec(`DROP TABLE future_return_label_legacy`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM database_maintenance
WHERE name='analytics_label_semantics_v2'`); err != nil {
		t.Fatal(err)
	}
	if err := migrateAnalyticsLabelSemantics(store); err != nil {
		t.Fatal(err)
	}
	var exists, marker int
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master
WHERE type='table' AND name='future_return_label_legacy')`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM database_maintenance
WHERE name='analytics_label_semantics_v2')`).Scan(&marker); err != nil {
		t.Fatal(err)
	}
	if exists != 1 || marker != 1 {
		t.Fatalf("legacy migration stopped before schema completion: table=%d marker=%d",
			exists, marker)
	}
}

func TestAnalyticsUnavailableWithoutCalendarUntilExplicitRebuild(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	completeArchiveFixture(t, store, "2026-09-04", 1, false)
	store.WithAnalyticsCalendar(nil)
	if _, err := store.SealArchiveRevision(ctx, "2026-09-04", "no-calendar"); err != nil {
		t.Fatalf("missing calendar must not block archiving: %v", err)
	}
	if features, _, err := store.DailyFeatures(ctx, "2026-09-04", "", graymarket.RankStock); err != nil || len(features) != 0 {
		t.Fatalf("features were built without a calendar: %v %v", features, err)
	}
	if _, err := store.RebuildCalendarDerivedAnalytics(ctx); err == nil {
		t.Fatal("explicit rebuild must refuse to run without a calendar")
	}
	setTestCalendar(t, store)
	rebuilt, err := store.RebuildCalendarDerivedAnalytics(ctx)
	if err != nil || rebuilt != 1 {
		t.Fatalf("explicit rebuild failed: rebuilt=%d err=%v", rebuilt, err)
	}
	features, _, err := store.DailyFeatures(ctx, "2026-09-04", "", graymarket.RankStock)
	if err != nil || len(features) != 1 {
		t.Fatalf("features missing after rebuild: %v %v", features, err)
	}
	labels, err := store.FutureReturnLabels(ctx, "2026-09-04", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	// The next trading day (09-07) has no archive yet, so the sealed day has
	// no forward target and the label set is legitimately empty.
	if len(labels) != 0 {
		t.Fatalf("labels exist without a target archive: %v", labels)
	}
	if again, err := store.RebuildCalendarDerivedAnalytics(ctx); err != nil || again != 0 {
		t.Fatalf("rebuild is not idempotent: again=%d err=%v", again, err)
	}
}

func TestExpiredCurrentCalendarCanRebuildCoveredHistoricalDate(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	// 2026 schedule is expired relative to the process time, but it still
	// covers this archive date explicitly.
	calendar, err := tradingcalendar.NewCalendar(nil, nil, "2026-09-10")
	if err != nil {
		t.Fatal(err)
	}
	store.WithAnalyticsCalendar(calendar)
	completeArchiveFixture(t, store, "2026-09-09", 1, false)
	if _, err := store.SealArchiveRevision(ctx, "2026-09-09", "historical"); err != nil {
		t.Fatal(err)
	}
	var revisionID string
	if err := store.db.QueryRow(`SELECT revision_id FROM daily_archive_current
WHERE trade_date='2026-09-09'`).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if err := store.RebuildAnalytics(ctx, revisionID); err != nil {
		t.Fatalf("covered historical date was blocked only because calendar expired today: %v", err)
	}
	if features, _, err := store.DailyFeatures(ctx, "2026-09-09", "", graymarket.RankStock); err != nil || len(features) != 1 {
		t.Fatalf("historical features were not rebuilt: %v %v", features, err)
	}
}
