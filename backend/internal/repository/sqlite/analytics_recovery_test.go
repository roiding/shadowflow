package sqlite

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
)

func TestSealRetriesAfterKlinesCommittedAndAnalyticsFailed(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	date := "2026-09-04"
	completeArchiveFixture(t, store, date, 1, false)
	if complete, err := store.HasStockKlineArchive(ctx, date); err != nil || !complete {
		t.Fatalf("kline fixture incomplete: %v %v", complete, err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER fail_features BEFORE INSERT ON daily_feature BEGIN SELECT RAISE(ABORT,'feature failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SealArchiveRevision(ctx, date, "attempt-one"); err == nil {
		t.Fatal("expected first seal failure")
	}
	revisions, err := store.ArchiveRevisions(ctx, date)
	if err != nil || len(revisions) != 0 {
		t.Fatalf("failed seal partially committed: %v %v", revisions, err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER fail_features`); err != nil {
		t.Fatal(err)
	}
	first, err := store.SealArchiveRevision(ctx, date, "attempt-two")
	if err != nil {
		t.Fatal(err)
	}
	features, _, err := store.DailyFeatures(ctx, date, "", graymarket.RankStock)
	if err != nil || len(features) != 1 {
		t.Fatalf("retry did not generate analytics: %v %v", features, err)
	}
	second, err := store.SealArchiveRevision(ctx, date, "attempt-three")
	if err != nil || second != first {
		t.Fatalf("unchanged seal was not idempotent: %v %v %v", first, second, err)
	}
	refreshedAt := "2026-09-07T01:02:03Z"
	if _, err := store.db.Exec(`UPDATE daily_archive_manifest SET updated_at=? WHERE trade_date=?`, refreshedAt, date); err != nil {
		t.Fatal(err)
	}
	third, err := store.SealArchiveRevision(ctx, date, "attempt-four")
	if err != nil || third != first {
		t.Fatalf("manifest-only refresh changed revision: %v %v", third, err)
	}
	var saved string
	if err := store.db.QueryRow(`SELECT manifest_json FROM daily_archive_revision WHERE revision_id=?`, first.RevisionID).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	var manifest repository.DailyArchiveManifest
	if err := json.Unmarshal([]byte(saved), &manifest); err != nil || manifest.UpdatedAt == nil || formatTimestamp(*manifest.UpdatedAt) != refreshedAt {
		t.Fatalf("seal still references old manifest: %s %v", saved, err)
	}
}

func TestSealRejectsRevisionIDReuseWithDifferentContent(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	setTestCalendar(t, store)
	ctx := context.Background()
	date := "2026-09-04"
	snapshot := completeArchiveFixture(t, store, date, 1, false)
	if _, err := store.SealArchiveRevision(ctx, date, "revision-one"); err != nil {
		t.Fatal(err)
	}
	snapshot.Records[0].ClosePrice = 42
	if err := store.SaveStockArchive(ctx, "dirty", snapshot, testMoneyPoints(snapshot)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveStockKlines(ctx, "dirty", testStockKlines(date, snapshot.SnapshotAt.Location(), snapshot.Records[0])); err != nil {
		t.Fatal(err)
	}
	// Same id as the current revision: the content change mints a derived
	// successor instead of rewriting the old revision in place.
	derived, err := store.SealArchiveRevision(ctx, date, "revision-one")
	if err != nil {
		t.Fatal(err)
	}
	if derived.RevisionID != "revision-one-r002" || derived.RevisionNo != 2 {
		t.Fatalf("derived successor revision is wrong: %+v", derived)
	}
	// Reusing the superseded revision id with yet another content version is
	// a conflict; only the current revision's own id derives a successor.
	snapshot.Records[0].ClosePrice = 43
	if err := store.SaveStockArchive(ctx, "dirty-2", snapshot, testMoneyPoints(snapshot)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveStockKlines(ctx, "dirty-2", testStockKlines(date, snapshot.SnapshotAt.Location(), snapshot.Records[0])); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SealArchiveRevision(ctx, date, "revision-one"); err == nil {
		t.Fatal("reusing an existing revision id with different content must fail")
	}
}

func TestSealRebuildsStaleAnalyticsWithoutNewRevision(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	date := "2026-09-04"
	completeArchiveFixture(t, store, date, 1, true)
	first, err := store.SealArchiveRevision(ctx, date, "revision-one")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE daily_feature_set SET feature_version='daily-features-v1'
WHERE revision_id=?`, first.RevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE daily_archive_manifest SET updated_at=?
WHERE trade_date=?`, formatTimestamp(time.Now().Add(time.Second)), date); err != nil {
		t.Fatal(err)
	}
	retried, err := store.SealArchiveRevision(ctx, date, "revision-two")
	if err != nil {
		t.Fatal(err)
	}
	if retried.RevisionID != first.RevisionID || retried.RevisionNo != first.RevisionNo {
		t.Fatalf("stale analytics minted a duplicate revision: first=%+v retried=%+v", first, retried)
	}
	var version string
	if err := store.db.QueryRow(`SELECT feature_version FROM daily_feature_set WHERE revision_id=?`,
		first.RevisionID).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != dailyFeatureVersion {
		t.Fatalf("stale feature set was not rebuilt: version=%s", version)
	}
	revisions, err := store.ArchiveRevisions(ctx, date)
	if err != nil || len(revisions) != 1 {
		t.Fatalf("analytics retry corrupted revision history: %+v %v", revisions, err)
	}
}

func TestDirtyRawTargetIsNotServedAsSealedRevision(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	snapshot := completeArchiveFixture(t, store, "2026-09-03", 1, true)
	completeArchiveFixture(t, store, "2026-09-04", 1, true)
	labels, err := store.FutureReturnLabelsByStatus(ctx, snapshot.TradeDate, "", "", 1, "")
	if err != nil || len(labels) == 0 {
		t.Fatalf("initial target label missing: %v %v", labels, err)
	}
	// Rewrite the single raw target table without sealing a successor. The
	// stale current pointer must not make this dirty generation readable.
	target := completeArchiveFixture(t, store, "2026-09-04", 1, false)
	target.Records[0].ClosePrice = 42
	if err := store.SaveStockArchive(ctx, "dirty-target", target,
		testMoneyPoints(target)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveStockKlines(ctx, "dirty-target",
		testStockKlines(target.TradeDate, target.SnapshotAt.Location(), target.Records[0])); err != nil {
		t.Fatal(err)
	}
	labels, err = store.FutureReturnLabelsByStatus(ctx, "2026-09-03", "", "", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(labels) == 1 {
		label := labels[0]
		if label.TargetRevisionID != "" ||
			label.LabelStatus != analyticsUnsealedTargetStatus ||
			label.TargetDate != "2026-09-04" {
			t.Fatalf("dirty target did not fall back to an explicit unsealed row: %+v", label)
		}
	} else if len(labels) != 0 {
		t.Fatalf("dirty target returned sealed stale rows: %+v", labels)
	}
}

func TestMiddleDateBackfillReplacesLabelTargetsAndFutureWindows(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	completeArchiveFixture(t, store, "2026-09-02", 1, true)
	completeArchiveFixture(t, store, "2026-09-04", 1, true)
	completeArchiveFixture(t, store, "2026-09-03", 1, true)
	labels, err := store.FutureReturnLabels(ctx, "2026-09-02", "", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	stocks := 0
	for _, label := range labels {
		if label.RankType != graymarket.RankStock {
			continue
		}
		stocks++
		if label.TargetDate != "2026-09-03" {
			t.Fatalf("stale horizon target retained: %v", label)
		}
	}
	if stocks != 1 {
		t.Fatalf("expected one current stock label, got %d", stocks)
	}
	features, set, err := store.DailyFeatures(ctx, "2026-09-04", "", graymarket.RankStock)
	if err != nil || len(features) != 1 || features[0].ConsecutiveInflowDays != 3 || len(set.SourceRevisions) != 3 {
		t.Fatalf("later window was not rebuilt: features=%v sources=%v err=%v", features, set.SourceRevisions, err)
	}
}

func TestHistoricalCorrectionCreatesNewRevisionAndRefreshesFutureFeatures(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	snapshot := completeArchiveFixture(t, store, "2026-09-03", 1, true)
	completeArchiveFixture(t, store, "2026-09-04", 1, true)
	snapshot.Records[0].MainMoneyInflow = -150
	snapshot.Records[0].DarkMoney = -100
	snapshot.Records[0].RegularMoney = -50
	if err := store.SaveStockArchive(ctx, "correction", snapshot, testMoneyPoints(snapshot)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveStockKlines(ctx, "correction", testStockKlines(snapshot.TradeDate, snapshot.SnapshotAt.Location(), snapshot.Records[0])); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SealArchiveRevision(ctx, snapshot.TradeDate, "fixture-"+snapshot.TradeDate); err != nil {
		t.Fatal(err)
	}
	corrected, err := store.SealArchiveRevision(ctx, snapshot.TradeDate, "fixture-"+snapshot.TradeDate)
	if err != nil {
		t.Fatal(err)
	}
	if corrected.RevisionNo != 2 {
		t.Fatalf("corrected archive did not create a new revision: %+v", corrected)
	}
	features, _, err := store.DailyFeatures(ctx, "2026-09-04", "", graymarket.RankStock)
	if err != nil || len(features) != 1 || features[0].ConsecutiveInflowDays != 1 {
		t.Fatalf("historical correction did not propagate: %v %v", features, err)
	}
}
