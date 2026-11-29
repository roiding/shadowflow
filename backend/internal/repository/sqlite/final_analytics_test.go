package sqlite

import (
	"context"
	"testing"

	"github.com/roiding/shadowflow/internal/graymarket"
)

func TestFinalUnsealedDailyOnlyTarget(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	completeArchiveFixture(t, store, "2026-09-07", 1, true)
	completeArchiveFixture(t, store, "2026-09-08", 1, true)
	base := saveDailyCloseOnlyFixture(t, store, "2026-09-10")
	base.Records[0].ClosePrice = 11
	base.Records = append(base.Records, graymarket.RankRecord{
		TradeDate: "2026-09-10", SnapshotAt: base.SnapshotAt, RankType: graymarket.RankStock,
		Rank: 2, Market: 0, Code: "000002", Name: "daily-only", QuoteAvailable: true,
		ClosePrice: 12, FetchedAt: base.SnapshotAt,
	})
	store.setDirtyDailyForTest(t, base)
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
		t.Fatalf("labels=%v err=%v", labels, err)
	}
	found := false
	for _, label := range labels {
		if label.Code == "000001" {
			found = true
			if label.TargetDate != "2026-09-10" || label.TargetRevisionID != "" || label.PathCloseDays != 0 || label.MaxFavorableReturn != 0 || label.MaxAdverseReturn != 0 {
				t.Fatalf("bad=%+v", label)
			}
		}
	}
	if !found {
		t.Fatalf("daily-only target missing: %+v", labels)
	}
}
