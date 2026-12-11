package limitup

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"
)

type recordingMembershipReader struct {
	themeCodes []string
	result     map[string]map[string][]string
}

func (reader *recordingMembershipReader) ReadThemeDayMembership(
	_ context.Context, _, _ string, _ string, themeCodes []string,
) (map[string]map[string][]string, error) {
	reader.themeCodes = append([]string(nil), themeCodes...)
	return reader.result, nil
}

func evidenceFit(cluster ThemeCluster) []themeFit {
	return []themeFit{{Cluster: cluster, Tag: ThemeTag{Code: cluster.Code, Name: cluster.Name}, Fit: cluster.Weight}}
}

func TestScoreTodayV2RepeatedLabelsOverSameMembersDoNotStack(t *testing.T) {
	memberCodes := []string{"000001", "000002", "000003"}
	robot := ThemeCluster{Code: "885517", Name: "机器人概念", MemberCount: 3, Weight: 0.5, MemberCodes: memberCodes}
	// The second label covers exactly the same sealed members.
	energy := ThemeCluster{Code: "885431", Name: "新能源汽车", MemberCount: 3, Weight: 0.6, MemberCodes: memberCodes}
	single := scoreTodayCandidatesV2(
		[]TodayCandidate{{Code: "600001", themeFits: evidenceFit(robot)}},
		nil, nil, nil, nil,
	)
	double := scoreTodayCandidatesV2(
		[]TodayCandidate{{Code: "600001", themeFits: append(evidenceFit(robot), evidenceFit(energy)...)}},
		nil, nil, nil, nil,
	)
	// The stronger direction wins the per-member quota comparison, and the
	// repeated label adds nothing beyond that stronger single direction.
	stronger := scoreTodayCandidatesV2(
		[]TodayCandidate{{Code: "600001", themeFits: evidenceFit(energy)}},
		nil, nil, nil, nil,
	)
	if math.Abs(double[0].Score-stronger[0].Score) > 1e-9 || double[0].Score <= single[0].Score {
		t.Fatalf("repeated labels must not stack evidence beyond the strongest direction: single=%v double=%v",
			single[0].Score, double[0].Score)
	}
}

func TestScoreTodayV2IndependentMembersAddBoundedEvidence(t *testing.T) {
	first := ThemeCluster{Code: "885517", Name: "机器人概念", MemberCount: 2, Weight: 0.5, MemberCodes: []string{"000001", "000002"}}
	second := ThemeCluster{Code: "885431", Name: "新能源汽车", MemberCount: 2, Weight: 0.5, MemberCodes: []string{"000003", "000004"}}
	fits := append(evidenceFit(first), evidenceFit(second)...)
	scored := scoreTodayCandidatesV2(
		[]TodayCandidate{{Code: "600001", themeFits: fits}},
		nil, nil, nil, nil,
	)
	// E = M·0.60 without membership days; q = 1-(1-E)^(1/2) per member.
	singleQuota := 1 - math.Pow(1-0.5*TodayMembershipBase, 1.0/2.0)
	expected := 100 * (1 - math.Pow(1-singleQuota, 4))
	if math.Abs(scored[0].Score-expected) > 1e-6 || scored[0].Score <= 100*singleQuota {
		t.Fatalf("independent sealed members must add evidence with diminishing returns: got=%v want≈%v",
			scored[0].Score, expected)
	}
	if scored[0].CrossMainlineCount != 2 || len(scored[0].ThemeEvidence) != 2 {
		t.Fatalf("both directions must stay visible as evidence: %+v", scored[0])
	}
}

func TestScoreTodayV2SingleDirectionRestoresEAndAppliesBrokenDiscount(t *testing.T) {
	cluster := ThemeCluster{Code: "885517", Name: "机器人概念", MemberCount: 1, Weight: 0.4, MemberCodes: []string{"000001"}}
	fits := evidenceFit(cluster)
	clean := scoreTodayCandidatesV2([]TodayCandidate{{Code: "600001", themeFits: fits}},
		nil, nil, nil, nil)
	if math.Abs(clean[0].Score-100*0.4*TodayMembershipBase) > 1e-9 || clean[0].BrokenDiscount != 0 {
		t.Fatalf("a single member direction must restore E exactly: %+v", clean[0])
	}
	broken := scoreTodayCandidatesV2([]TodayCandidate{{Code: "600001", themeFits: fits}},
		nil, nil, nil, map[string]struct{}{"600001": {}})
	if math.Abs(broken[0].Score-100*0.4*TodayMembershipBase*TodayBrokenCandidateDiscount) > 1e-9 ||
		math.Abs(broken[0].BrokenDiscount-0.2) > 1e-9 {
		t.Fatalf("a broken-pool candidate must keep the 20%% discount: %+v", broken[0])
	}
}

func TestScoreTodayV2QuotesNeverChangeTheRank(t *testing.T) {
	cluster := ThemeCluster{Code: "885517", Name: "机器人概念", MemberCount: 1, Weight: 0.5, MemberCodes: []string{"000001"}}
	candidates := []TodayCandidate{
		{Code: "600001", Name: "强承接", themeFits: evidenceFit(cluster)},
		{Code: "600002", Name: "弱承接", themeFits: []themeFit{{Cluster: cluster, Tag: ThemeTag{Code: cluster.Code}, Fit: cluster.Weight * 0.5}}},
	}
	static := scoreTodayCandidatesV2(candidates, nil, nil, nil, nil)
	now := time.Date(2026, 11, 6, 10, 30, 0, 0, Shanghai())
	live := scoreTodayCandidatesV2([]TodayCandidate{
		{Code: "600001", Name: "强承接", themeFits: evidenceFit(cluster)},
		{Code: "600002", Name: "弱承接", themeFits: []themeFit{{Cluster: cluster, Tag: ThemeTag{Code: cluster.Code}, Fit: cluster.Weight * 0.5}}},
	}, map[string]LiveQuote{
		"600001": {Code: "600001", Available: true, PreviousClose: 10, HighPrice: 10.9, ChangePct: 0.08, TurnoverRate: 0.2, Turnover: 500_000_000, FetchedAt: now, ListingDate: "20200101"},
		"600002": {Code: "600002", Available: true, PreviousClose: 10, HighPrice: 10.1, ChangePct: 0.005, TurnoverRate: 0.002, Turnover: 1_000_000, FetchedAt: now, ListingDate: "20200101"},
	}, nil, nil, nil)
	for index := range static {
		if static[index].Code != live[index].Code ||
			math.Abs(static[index].Score-live[index].Score) > 1e-9 {
			t.Fatalf("quotes must not change rank or score: static=%+v live=%+v", static, live)
		}
	}
}

func TestMainlineCandidateGroupsSortByDirectionSpecificScore(t *testing.T) {
	member := func(code string) ThemeCluster {
		return ThemeCluster{
			Code: code, Name: code, MemberCount: 1, Weight: 0.6,
			MemberCodes: []string{"000001"},
		}
	}
	robot := member("885517")
	energy := member("885431")
	candidates := []TodayCandidate{
		{
			Code: "600001", Score: 90,
			themeFits: []themeFit{
				{Cluster: robot, Tag: ThemeTag{Code: robot.Code}, Fit: 0.2},
				{Cluster: energy, Tag: ThemeTag{Code: energy.Code}, Fit: 0.6},
			},
		},
		{
			Code: "600002", Score: 30,
			themeFits: []themeFit{
				{Cluster: robot, Tag: ThemeTag{Code: robot.Code}, Fit: 0.6},
			},
		},
	}
	groups := buildMainlineCandidateGroups(candidates, []ThemeCluster{robot, energy}, 10)
	var robotGroup TodayMainlineGroup
	for _, group := range groups {
		if group.Theme.Code == robot.Code {
			robotGroup = group
			break
		}
	}
	if len(robotGroup.Candidates) != 2 ||
		robotGroup.Candidates[0].Code != "600002" ||
		math.Abs(robotGroup.Candidates[0].MainlineFit-0.6*TodayMembershipBase) > 1e-9 ||
		robotGroup.Candidates[0].MainlineScore != robotGroup.Candidates[0].MainlineFit ||
		robotGroup.Candidates[0].HistoryScore != 0 ||
		robotGroup.Candidates[0].Score <= robotGroup.Candidates[1].Score ||
		math.Abs(robotGroup.Candidates[0].Score-100*robotGroup.Candidates[0].MainlineScore) > 1e-9 {
		t.Fatalf("each group must rank by its own E, independent of the global combined score: %+v", robotGroup)
	}
}

func TestAnalyzeTodayV2UsesPerDayMembershipForHistoryBoost(t *testing.T) {
	snapshot := IntradaySnapshot{
		TradeDate: "2026-11-06", Source: SourceTHS, Scope: ScopeDefault,
		FetchedAt:   time.Date(2026, 11, 6, 10, 0, 0, 0, Shanghai()),
		TradeStatus: "open", SealedCount: 2, ArchivedThrough: "2026-11-05",
		Events: []Event{
			{TradeDate: "2026-11-06", Code: "000001", Name: "甲", MarketID: 33, MarketType: "HS", Pool: PoolSealed},
			{TradeDate: "2026-11-06", Code: "000002", Name: "乙", MarketID: 33, MarketType: "HS", Pool: PoolSealed},
		},
	}
	history := Dataset{
		Days: []Day{
			{TradeDate: "2026-11-04", SealedCount: 3},
			{TradeDate: "2026-11-05", SealedCount: 3},
		},
		Events: []Event{
			{TradeDate: "2026-11-04", Code: "000001", Pool: PoolSealed},
			{TradeDate: "2026-11-04", Code: "000002", Pool: PoolSealed},
			{TradeDate: "2026-11-04", Code: "600001", Pool: PoolSealed},
			{TradeDate: "2026-11-05", Code: "000001", Pool: PoolSealed},
			{TradeDate: "2026-11-05", Code: "000002", Pool: PoolSealed},
			{TradeDate: "2026-11-05", Code: "600002", Pool: PoolSealed},
			{TradeDate: "2026-11-04", Code: "600002", Pool: PoolSealed},
		},
	}
	tag := ThemeTag{Code: "885517", Name: "机器人概念", Occurrences: 2}
	other := ThemeTag{Code: "885999", Name: "旁支题材", Occurrences: 1}
	profiles := map[string]ThemeStockProfile{
		"000001": {Code: "000001", Name: "甲", Tags: []ThemeTag{tag}},
		"000002": {Code: "000002", Name: "乙", Tags: []ThemeTag{tag}},
		"600001": {Code: "600001", Name: "候选一", Tags: []ThemeTag{tag}},
		"600002": {Code: "600002", Name: "候选二", Tags: []ThemeTag{tag}},
	}
	// Extra labeled stocks keep the theme from covering the whole universe;
	// otherwise e would equal n and the concentration term would be 0.
	for index := 0; index < 4; index++ {
		code := fmt.Sprintf("70000%d", index)
		profiles[code] = ThemeStockProfile{Code: code, Name: code, Tags: []ThemeTag{other}}
	}
	universe := ThemeUniverse{THS: ThemeUniverseScope{
		Size:            len(profiles),
		ThemeMembership: map[string]int{"885517": 2, "885999": 6},
	}, SealedTHS: fixedInt(4)}
	reader := &recordingMembershipReader{result: map[string]map[string][]string{
		"885517": {
			"2026-11-04": {"000001", "000002", "600001", "600002"},
			// Candidate 600001 sealed only on 2026-11-04, so every edge stays
			// at one common day and stays unqualified; candidate 600002 sealed
			// on both days and shares the theme on both per-day records, so
			// its edge to 000002 qualifies with two common days.
			"2026-11-05": {"000001", "000002", "600002"},
		},
	}}
	input := TodayInput{
		Snapshot: snapshot, History: history, HistoryFrom: "2025-11-06",
		LookbackDays: 365, MinOverlap: 1, TopCores: 2, CandidateLimit: 5,
		ThemeProfiles: profiles, ThemeUniverse: universe, ThemeDayMembership: reader,
	}
	result, err := AnalyzeToday(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if len(reader.themeCodes) != 1 || reader.themeCodes[0] != "885517" {
		t.Fatalf("membership must be loaded for the mainline themes: %+v", reader.themeCodes)
	}
	byCode := make(map[string]TodayCandidate, len(result.Candidates))
	for _, candidate := range result.Candidates {
		byCode[candidate.Code] = candidate
	}
	strong, strongOK := byCode["600002"]
	weak, weakOK := byCode["600001"]
	if !strongOK || !weakOK {
		t.Fatalf("both labeled candidates must be ranked: %+v", result.Candidates)
	}
	if strong.Score <= weak.Score {
		t.Fatalf("the candidate with the qualified two-day edge must outrank the one-day edge: %+v %+v", strong, weak)
	}
	if strong.ThemeEvidence[0].CommonDays != 2 || weak.ThemeEvidence[0].CommonDays != 0 ||
		weak.ThemeEvidence[0].QualifiedEdges != 0 {
		t.Fatalf("common-day evidence was not computed from the per-day records: %+v %+v", strong, weak)
	}
	if math.Abs(strong.ThemeEvidence[0].Strength-clusterStrength(result.ThemeMainline)) > 1e-9 {
		t.Fatalf("evidence strength must equal the direction strength: %+v", strong.ThemeEvidence[0])
	}
}

func TestScoreTodayV2SortsMainlineCodesByDirectionEvidenceDescending(t *testing.T) {
	first := ThemeCluster{Code: "885001", Name: "高M无历史", MemberCount: 2, Weight: 0.45, MemberCodes: []string{"000001", "000002"}}
	second := ThemeCluster{Code: "885002", Name: "次高M强历史", MemberCount: 2, Weight: 0.42, MemberCodes: []string{"000003", "000004"}}
	sealDates := map[string]map[string]struct{}{
		"600001": {"2026-11-01": {}, "2026-11-02": {}, "2026-11-03": {}, "2026-11-04": {}, "2026-11-05": {}},
		"000003": {"2026-11-01": {}, "2026-11-02": {}, "2026-11-03": {}, "2026-11-04": {}, "2026-11-05": {}},
	}
	membership := map[string]map[string][]string{
		"885002": {
			"2026-11-01": {"600001", "000003"},
			"2026-11-02": {"600001", "000003"},
			"2026-11-03": {"600001", "000003"},
			"2026-11-04": {"600001", "000003"},
			"2026-11-05": {"600001", "000003"},
		},
	}
	scored := scoreTodayCandidatesV2([]TodayCandidate{{
		Code:      "600001",
		Name:      "跨主线股",
		themeFits: append(evidenceFit(first), evidenceFit(second)...),
	}}, nil, sealDates, membership, nil)
	if len(scored) != 1 || len(scored[0].MainlineCodes) != 2 || scored[0].MainlineCodes[0] != "885002" {
		t.Fatalf("mainline_codes must be sorted by direction E descending: %+v", scored)
	}
}

func clusterStrength(mainline []ThemeCluster) float64 {
	if len(mainline) == 0 {
		return 0
	}
	return mainline[0].Weight
}
