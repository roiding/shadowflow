package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/limitup"
	"github.com/roiding/shadowflow/internal/thsfocus"
)

func accumulatedThemeSnapshot(tradeDate string, stocks ...thsfocus.TabStock) thsfocus.Snapshot {
	snapshot := focusTestSnapshot()
	snapshot.TradeDate = tradeDate
	snapshot.FetchedAt = time.Date(2026, 1, 20, 16, 0, 0, 0, thsfocus.Shanghai())
	if tradeDate != "2026-01-20" {
		snapshot.FetchedAt = time.Date(2026, 11, 6, 16, 0, 0, 0, thsfocus.Shanghai())
	}
	if tradeDate == "2026-11-06" {
		snapshot.FetchedAt = time.Date(2026, 11, 6, 16, 0, 0, 0, thsfocus.Shanghai())
	}
	if tradeDate == "2026-11-05" {
		snapshot.FetchedAt = time.Date(2026, 11, 5, 16, 0, 0, 0, thsfocus.Shanghai())
	}
	snapshot.Tabs = []thsfocus.Tab{
		{Name: "名称炒作", Rank: 1, Stocks: stocks},
	}
	snapshot.Comparison = json.RawMessage(fmt.Sprintf(`{"today_date":%q,"yesterday_date":%q,"board_list":[],"one_board":[]}`, tradeDate, tradeDate))
	return snapshot
}

func TestReadAccumulatedThemeProfilesIgnoresLookbackWindow(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	old := accumulatedThemeSnapshot("2026-01-20",
		thsfocus.TabStock{Code: "000003", Name: "早期样本", MarketID: 33, Reason: "放量涨停"},
	)
	if err := store.SaveThsFocus(ctx, old); err != nil {
		t.Fatal(err)
	}
	recent := accumulatedThemeSnapshot("2026-11-06",
		thsfocus.TabStock{Code: "000001", Name: "样本", MarketID: 33, Reason: "放量涨停"},
		thsfocus.TabStock{Code: "000002", Name: "同题材样本", MarketID: 33, Reason: "放量涨停"},
	)
	if err := store.SaveThsFocus(ctx, recent); err != nil {
		t.Fatal(err)
	}
	// A one-year lookback window that starts after the January archive must
	// lose the early label.
	windowed, err := store.ReadThemeProfiles(ctx, "2026-02-01", "2026-11-06", thsfocus.ScopeDefault, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(windowed) != 2 {
		t.Fatalf("windowed read must truncate to its window: %+v", windowed)
	}
	profiles, coverage, err := store.ReadAccumulatedThemeProfiles(ctx, "2026-11-06", thsfocus.ScopeDefault, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles) != 3 {
		t.Fatalf("accumulated labels must survive beyond any lookback window: %+v", profiles)
	}
	if coverage.FirstDate != "2026-01-20" || coverage.AsOf != "2026-11-06" || coverage.StockCount != 3 {
		t.Fatalf("accumulated coverage metadata is wrong: %+v", coverage)
	}
	for _, profile := range profiles {
		if profile.Code == "000003" && (len(profile.Tags) != 1 || profile.Tags[0].FirstDate != "2026-01-20") {
			t.Fatalf("early label lost its own first-observed date: %+v", profile)
		}
	}
	if _, _, err := store.ReadAccumulatedThemeProfiles(ctx, "2026-13-01", thsfocus.ScopeDefault, nil); err == nil {
		t.Fatal("an invalid asOf must be rejected")
	}
}

func TestReadThemeDayMembershipUsesPerDayClassification(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.SaveThsFocus(ctx, accumulatedThemeSnapshot("2026-01-20",
		thsfocus.TabStock{Code: "000003", Name: "早期样本", MarketID: 33, Reason: "放量涨停"},
	)); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveThsFocus(ctx, accumulatedThemeSnapshot("2026-11-06",
		thsfocus.TabStock{Code: "000001", Name: "样本", MarketID: 33, Reason: "放量涨停"},
		thsfocus.TabStock{Code: "000002", Name: "同题材样本", MarketID: 33, Reason: "放量涨停"},
	)); err != nil {
		t.Fatal(err)
	}
	membership, err := store.ReadThemeDayMembership(ctx, "2026-01-01", "2026-11-06", thsfocus.ScopeDefault, []string{"名称炒作"})
	if err != nil {
		t.Fatal(err)
	}
	theme := membership["名称炒作"]
	if len(theme) != 2 ||
		len(theme["2026-01-20"]) != 1 || theme["2026-01-20"][0] != "000003" ||
		len(theme["2026-11-06"]) != 2 {
		t.Fatalf("per-day classification records are wrong: %+v", theme)
	}
	// Outside the requested window the January record must not appear.
	narrow, err := store.ReadThemeDayMembership(ctx, "2026-02-01", "2026-11-06", thsfocus.ScopeDefault, []string{"名称炒作"})
	if err != nil {
		t.Fatal(err)
	}
	if len(narrow["名称炒作"]) != 1 {
		t.Fatalf("membership must respect the evidence window: %+v", narrow)
	}
	if _, err := store.ReadThemeDayMembership(ctx, "2026-02-01", "2026-11-06", thsfocus.ScopeDefault, nil); err != nil {
		t.Fatalf("an empty theme list is not an error: %v", err)
	}
	if _, err := store.ReadThemeDayMembership(ctx, "2026-02-01", "2027-11-06", thsfocus.ScopeDefault, []string{"名称炒作"}); err == nil {
		t.Fatal("an invalid evidence window must be rejected")
	}
	var _ limitup.ThemeDayMembershipReader = store
	var _ limitup.ThemeAccumulatedReader = store
}

func TestAccumulatedThemeCoverageDoesNotDescribeUntouchedStock(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.SaveThsFocus(ctx, accumulatedThemeSnapshot("2026-11-05",
		thsfocus.TabStock{Code: "000001", Name: "甲", MarketID: 33, Reason: "放量涨停"},
		thsfocus.TabStock{Code: "000002", Name: "乙", MarketID: 33, Reason: "放量涨停"},
	)); err != nil {
		t.Fatal(err)
	}
	profiles, coverage, err := store.ReadAccumulatedThemeProfiles(
		ctx, "2026-11-06", thsfocus.ScopeDefault, []string{"000001", "009999"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles) != 1 || profiles[0].Code != "000001" {
		t.Fatalf("code-filtered profile returned unrelated stocks: %+v", profiles)
	}
	// Coverage describes the date universe, not only the filter. This is the
	// honest U denominator and must remain stable across candidate filters.
	if coverage.StockCount != 2 || coverage.FirstDate != "2026-11-05" {
		t.Fatalf("coverage changed with a stock filter: %+v", coverage)
	}
	all, allCoverage, err := store.ReadAccumulatedThemeProfiles(
		ctx, "2026-11-06", thsfocus.ScopeDefault, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || allCoverage != coverage {
		t.Fatalf("coverage is not the same-scope accumulated universe: all=%+v coverage=%+v", all, allCoverage)
	}
}
