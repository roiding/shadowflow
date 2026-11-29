package limitup

import (
	"testing"
	"time"
)

func TestAttachTodayDisplayQuotesNeverChangesRank(t *testing.T) {
	base := TodayNetwork{
		Candidates: []TodayCandidate{
			{Code: "000001", Name: "甲", Score: 20},
			{Code: "000002", Name: "乙", Score: 10},
		},
	}
	snapshotAt := time.Date(2026, 11, 6, 10, 42, 0, 0, Shanghai())
	quotes := map[string]LiveQuote{
		"000001": {
			Code: "000001", Available: true, PreviousClose: 10, HighPrice: 10.4,
			ChangePct: 0.04, TurnoverRate: 0.03, Turnover: 100_000_000,
			FetchedAt: snapshotAt, ListingDate: "20200101",
		},
	}
	attached := AttachTodayDisplayQuotes(base, quotes)
	if attached.Candidates[0].Code != "000001" || attached.Candidates[0].Score != 20 ||
		attached.Candidates[1].Code != "000002" || attached.Candidates[1].Score != 10 {
		t.Fatalf("display quotes must not change the order or the score: %+v", attached.Candidates)
	}
	if !attached.Candidates[0].LiveAvailable || attached.Candidates[1].LiveAvailable ||
		!attached.LiveUnavailable || !attached.LiveCandidate {
		t.Fatalf("missing quotes must be disclosed as partial: %+v", attached)
	}
	if attached.Candidates[0].DarkMoney != nil || attached.Candidates[0].DarkMoneyPct != nil ||
		attached.Candidates[0].darkMoneyAvailable {
		t.Fatalf("display quotes must never invent an intraday dark-money ratio: %+v", attached.Candidates[0])
	}
	if attached.QuoteFetchedAt == nil || !attached.QuoteFetchedAt.Equal(snapshotAt) {
		t.Fatalf("quote timestamp was not attached: %+v", attached.QuoteFetchedAt)
	}
}

func TestAttachTodayDisplayQuotesWithoutQuotesKeepsBaseUnchanged(t *testing.T) {
	base := TodayNetwork{Candidates: []TodayCandidate{{Code: "000001", Score: 20}}}
	attached := AttachTodayDisplayQuotes(base, nil)
	if len(attached.Candidates) != 1 || attached.Candidates[0].Score != 20 ||
		attached.LiveCandidate || attached.LiveUnavailable {
		t.Fatalf("a nil quote map must leave the local ranking untouched: %+v", attached)
	}
}

func TestTodayThemeCommonDaysRequiresQualifiedEdgesAndUnion(t *testing.T) {
	cluster := ThemeCluster{Code: "885517", MemberCount: 2, MemberCodes: []string{"000001", "000002"}}
	sealDates := map[string]map[string]struct{}{
		"600001": {"2026-11-03": {}, "2026-11-04": {}, "2026-11-05": {}},
		"000001": {"2026-11-03": {}, "2026-11-04": {}},
		"000002": {"2026-11-04": {}},
		"000003": {"2026-11-05": {}},
	}
	membership := map[string]map[string][]string{
		"885517": {
			"2026-11-03": {"600001", "000001"},
			"2026-11-04": {"600001", "000001", "000002"},
			"2026-11-05": {"600001", "000003"},
		},
	}
	common, edges := todayThemeCommonDays("600001", cluster, sealDates, membership)
	if common != 2 || edges != 1 {
		t.Fatalf("only the qualified edge with two shared days must count: K=%d edges=%d", common, edges)
	}
	// The second member shares one day only: it must not add its date into
	// the union, and its single day must not become an edge.
	weakCluster := ThemeCluster{Code: "885517", MemberCount: 2, MemberCodes: []string{"000002", "000003"}}
	common, edges = todayThemeCommonDays("600001", weakCluster, sealDates, membership)
	if common != 0 || edges != 0 {
		t.Fatalf("two single-day edges must not combine into strong evidence: K=%d edges=%d", common, edges)
	}
	if common, edges := todayThemeCommonDays("600001", cluster, sealDates, nil); common != 0 || edges != 0 {
		t.Fatalf("a missing membership record must degrade to zero evidence: K=%d edges=%d", common, edges)
	}
}
