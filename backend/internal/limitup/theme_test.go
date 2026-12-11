package limitup

import (
	"fmt"
	"math"
	"testing"
	"time"
)

func TestBuildThemeAnalysisDeduplicatesSharedThemeDays(t *testing.T) {
	profiles := map[string]ThemeStockProfile{
		"000001": {
			Code: "000001", Name: "中心股", LabelDays: 3,
			Tags: []ThemeTag{
				{Code: "885517", Name: "机器人概念", Occurrences: 3, LastDate: "2026-11-06"},
				{Code: "885431", Name: "新能源汽车", Occurrences: 1, LastDate: "2026-11-04"},
			},
		},
		"000002": {
			Code: "000002", Name: "同题材股", LabelDays: 2,
			Tags: []ThemeTag{{Code: "885517", Name: "机器人概念", Occurrences: 2, LastDate: "2026-11-06"}},
		},
	}
	rows := []ThemeCooccurrence{
		{TradeDate: "2026-11-06", ThemeCode: "885517", ThemeName: "机器人概念", PeerCode: "000002", PeerName: "同题材股"},
		{TradeDate: "2026-11-05", ThemeCode: "885517", ThemeName: "机器人概念", PeerCode: "000002", PeerName: "同题材股"},
		// A second shared theme on the same day must not inflate the day count.
		{TradeDate: "2026-11-05", ThemeCode: "885431", ThemeName: "新能源汽车", PeerCode: "000002", PeerName: "同题材股"},
	}
	raw := []Link{{Code: "000002", Name: "同题材股", OverlapDays: 3}}
	analysis := BuildThemeAnalysis("000001", profiles, rows, raw)
	if analysis.TotalLinks != 1 || len(analysis.Links) != 1 {
		t.Fatalf("unexpected theme links: %+v", analysis)
	}
	link := analysis.Links[0]
	if link.Code != "000002" || link.ThemeDays != 2 || link.CoSealDays != 3 ||
		link.ThemePurity != float64(2)/3 || link.LastSharedDate != "2026-11-06" ||
		len(link.SharedThemes) != 2 || len(link.SharedDates) != 2 {
		t.Fatalf("unexpected theme link: %+v", link)
	}
	if link.ThemeJaccard <= 0 || link.ThemeSimilarity <= 0 || link.LabelCoverage <= 0 {
		t.Fatalf("theme similarity metrics were not calculated: %+v", link)
	}
}

func TestComputeThemeMainlineExcludesUnclassifiedBuckets(t *testing.T) {
	profiles := map[string]ThemeStockProfile{
		"000001": {
			Code: "000001", Name: "A", LabelDays: 3,
			Tags: []ThemeTag{
				{Code: "885517", Name: "机器人概念", Occurrences: 3},
				{Code: "000000", Name: "其他概念", Occurrences: 2},
			},
		},
		"000002": {
			Code: "000002", Name: "B", LabelDays: 3,
			Tags: []ThemeTag{
				{Code: "885517", Name: "机器人概念", Occurrences: 2},
				{Code: "000000", Name: "其他概念", Occurrences: 2},
			},
		},
	}
	mainline := ComputeThemeMainline([]TodayMember{
		{Code: "000001", CoreScore: 50},
		{Code: "000002", CoreScore: 40},
	}, profiles, time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai()), nil, nil, ThemeUniverse{})
	if len(mainline) != 1 || mainline[0].Code != "885517" || mainline[0].MemberCount != 2 {
		t.Fatalf("unclassified bucket leaked into mainline: %+v", mainline)
	}
}

func TestThemeMatchScoreIgnoresUnclassifiedTags(t *testing.T) {
	if isUnclassifiedThemeName("其他电子") {
		t.Fatal("a real theme containing 其他 must not be filtered")
	}
	fits := candidateThemeFits([]ThemeTag{
		{Code: "000000", Name: "其他概念", Occurrences: 5},
		{Code: "885517", Name: "机器人概念", Occurrences: 2},
	}, []ThemeCluster{{Code: "885517", Name: "机器人概念", Weight: 0.8}})
	if len(fits) != 1 || fits[0].Tag.Code != "885517" ||
		math.Abs(fits[0].Fit-0.8) > 1e-9 {
		t.Fatalf("unclassified tag must not join the direction, fit must equal M: %+v", fits)
	}
}

func TestCandidateThemeFitsCarryDirectionStrengthWithoutLabelFrequency(t *testing.T) {
	tags := []ThemeTag{
		{Code: "885517", Name: "机器人概念", Occurrences: 4},
		{Code: "885431", Name: "新能源汽车", Occurrences: 4},
		{Code: "885806", Name: "华为概念", Occurrences: 4},
		{Code: "885806", Name: "华为概念", Occurrences: 40},
	}
	mainline := []ThemeCluster{
		{Code: "885517", Name: "机器人概念", Weight: 1},
		{Code: "885431", Name: "新能源汽车", Weight: 0.8},
		{Code: "885806", Name: "华为概念", Weight: 0.6},
	}
	fits := candidateThemeFits(tags, mainline)
	if len(fits) != 3 {
		t.Fatalf("all matching mainlines must be retained, duplicates deduped: %+v", fits)
	}
	for _, fit := range fits {
		if math.Abs(fit.Fit-fit.Cluster.Weight) > 1e-9 {
			t.Fatalf("fit must be the direction strength, not scaled by label frequency: %+v", fit)
		}
	}
}

func TestThemeMainlineKeepsFixedRangeWithoutNormalisation(t *testing.T) {
	lastSeal := time.Date(2026, 11, 11, 13, 30, 0, 0, Shanghai())
	asOf := time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai())
	tag := ThemeTag{Code: "885517", Name: "机器人概念", Occurrences: 4, RecentOccurrences: 2}
	other := ThemeTag{Code: "885999", Name: "其他方向", Occurrences: 2}
	profiles := map[string]ThemeStockProfile{
		"000001": {Code: "000001", Tags: []ThemeTag{tag}},
		"000002": {Code: "000002", Tags: []ThemeTag{tag}},
	}
	// Eight additional labeled stocks exist in the universe under another
	// theme; only these two sealed under the robot theme, so the expected
	// count e stays below n and the single direction keeps its absolute
	// weakness instead of being renormalised back to 1.
	for index := 0; index < 8; index++ {
		code := fmt.Sprintf("1000%02d", index)
		profiles[code] = ThemeStockProfile{Code: code, Tags: []ThemeTag{other}}
	}
	members := []TodayMember{
		{Code: "000001", CoreScore: 50, LastLimitAt: &lastSeal},
		{Code: "000002", CoreScore: 50, LastLimitAt: &lastSeal},
	}
	universe := ThemeUniverse{THS: ThemeUniverseScope{
		Size:            len(profiles),
		ThemeMembership: map[string]int{tag.Code: 2, other.Code: 8},
	}, SealedTHS: fixedInt(2)}
	mainline := ComputeThemeMainline(members, profiles, asOf, nil, nil, universe)
	if len(mainline) != 1 {
		t.Fatalf("unexpected mainline: %+v", mainline)
	}
	cluster := mainline[0]
	freshness := themeFreshness(&lastSeal, asOf, 2)
	expectedCount := 2.0 * 2.0 / float64(len(profiles))
	concentration := (2.0 - expectedCount) / (2.0 + expectedCount)
	expected := (2.0 / 5.0) * concentration * 1.0 * freshness
	if cluster.Concentration == nil || cluster.ExpectedSealCount == nil ||
		math.Abs(*cluster.ExpectedSealCount-expectedCount) > 1e-9 ||
		math.Abs(*cluster.Concentration-concentration) > 1e-9 {
		t.Fatalf("concentration must use the same labeled universe: %+v", cluster)
	}
	if math.Abs(cluster.Weight-expected) > 1e-9 || cluster.Weight >= 1 {
		t.Fatalf("the only mainline must keep its absolute weakness: got=%v want=%v", cluster.Weight, expected)
	}
}

func TestThemeMainlineWideThemeWithNaturalCoverageHasNoConcentrationBonus(t *testing.T) {
	asOf := time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai())
	wide := ThemeTag{Code: "885999", Name: "宽主题"}
	profiles := make(map[string]ThemeStockProfile)
	members := make([]TodayMember, 0, 20)
	for index := 0; index < 20; index++ {
		code := fmt.Sprintf("2000%02d", index)
		profiles[code] = ThemeStockProfile{Code: code, Tags: []ThemeTag{wide}}
		members = append(members, TodayMember{Code: code, LastLimitAt: &asOf})
	}
	universe := ThemeUniverse{
		THS: ThemeUniverseScope{
			Size: 100, ThemeMembership: map[string]int{wide.Code: 100},
		},
		SealedTHS: fixedInt(20),
	}
	mainline := ComputeThemeMainline(members, profiles, asOf, nil, nil, universe)
	if len(mainline) != 1 || mainline[0].ExpectedSealCount == nil ||
		mainline[0].Concentration == nil || *mainline[0].Concentration != 0 ||
		mainline[0].Weight != 0 {
		t.Fatalf("a wide theme sealing at its natural rate must get zero concentration and strength: %+v", mainline)
	}
}

func TestThemeConcentrationRequiresSameUniverseAndDisclosesGaps(t *testing.T) {
	expected, concentration, ok := themeConcentration("885517", 2, 2, ThemeUniverse{})
	if ok || expected != nil || concentration != nil {
		t.Fatalf("a missing universe must be disclosed as unavailable: %+v %+v %v", expected, concentration, ok)
	}
	boardScope := ThemeUniverseScope{Size: 100, ThemeMembership: map[string]int{"em:concept:BK1": 10}}
	expected, concentration, ok = themeConcentration("em:concept:BK1", 2, 2,
		ThemeUniverse{Board: &boardScope})
	if !ok || expected == nil || concentration == nil ||
		math.Abs(*expected-0.2) > 1e-9 || math.Abs(*concentration-(1.8/2.2)) > 1e-9 {
		t.Fatalf("board themes must use the board universe: %+v %+v %v", expected, concentration, ok)
	}
}

func TestThemeConcentrationUsesAllLabeledSealedStocksForS(t *testing.T) {
	asOf := time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai())
	narrow := ThemeTag{Code: "885517", Name: "窄主题"}
	wide := ThemeTag{Code: "885999", Name: "宽主题"}
	profiles := map[string]ThemeStockProfile{
		"000001": {Code: "000001", Tags: []ThemeTag{narrow}},
		"000002": {Code: "000002", Tags: []ThemeTag{narrow}},
	}
	members := []TodayMember{
		{Code: "000001", LastLimitAt: &asOf},
		{Code: "000002", LastLimitAt: &asOf},
	}
	for index := 0; index < 18; index++ {
		code := fmt.Sprintf("1000%02d", index)
		profiles[code] = ThemeStockProfile{Code: code, Tags: []ThemeTag{wide}}
		members = append(members, TodayMember{Code: code, LastLimitAt: &asOf})
	}
	universe := ThemeUniverse{
		THS: ThemeUniverseScope{
			Size: 100, ThemeMembership: map[string]int{narrow.Code: 20, wide.Code: 80},
		},
		SealedTHS: fixedInt(20),
	}
	mainline := ComputeThemeMainline(members, profiles, asOf, nil, nil, universe)
	var got ThemeCluster
	for _, cluster := range mainline {
		if cluster.Code == narrow.Code {
			got = cluster
			break
		}
	}
	if got.ExpectedSealCount == nil || got.Concentration == nil ||
		math.Abs(*got.ExpectedSealCount-4) > 1e-9 ||
		math.Abs(*got.Concentration) > 1e-9 || !got.ConcentrationAvailable {
		t.Fatalf("S must be all labeled sealed stocks, not this direction's n: %+v", got)
	}
}

func TestThemeMainlineWithoutIndependentSealedCountDisclosesUnavailable(t *testing.T) {
	asOf := time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai())
	tag := ThemeTag{Code: "885517", Name: "窄主题"}
	profiles := map[string]ThemeStockProfile{
		"000001": {Code: "000001", Tags: []ThemeTag{tag}},
		"000002": {Code: "000002", Tags: []ThemeTag{tag}},
		"100001": {Code: "100001", Tags: []ThemeTag{{Code: "885999", Name: "其他"}}},
	}
	members := []TodayMember{
		{Code: "000001", LastLimitAt: &asOf},
		{Code: "000002", LastLimitAt: &asOf},
		{Code: "100001", LastLimitAt: &asOf},
	}
	mainline := ComputeThemeMainline(members, profiles, asOf, nil, nil, ThemeUniverse{
		THS: ThemeUniverseScope{Size: 100, ThemeMembership: map[string]int{
			"885517": 20, "885999": 80,
		}},
	})
	if len(mainline) == 0 {
		t.Fatal("expected a mainline")
	}
	for _, cluster := range mainline {
		if cluster.ConcentrationAvailable || cluster.ExpectedSealCount != nil || cluster.Concentration != nil {
			t.Fatalf("without all-sealed S, concentration cannot pretend to be precise: %+v", cluster)
		}
	}
}

func TestThemeMainlineIgnoresHistoricalLabelDate(t *testing.T) {
	recent := ThemeTag{Code: "885517", Name: "机器人概念", Occurrences: 3, LastDate: "2026-11-10"}
	stale := ThemeTag{Code: "885431", Name: "新能源汽车", Occurrences: 3, LastDate: "2026-01-10"}
	profiles := map[string]ThemeStockProfile{
		"000001": {Code: "000001", Name: "A", LabelDays: 3, Tags: []ThemeTag{recent, stale}},
		"000002": {Code: "000002", Name: "B", LabelDays: 3, Tags: []ThemeTag{recent, stale}},
	}
	mainline := ComputeThemeMainline([]TodayMember{
		{Code: "000001", CoreScore: 50, LastLimitAt: timePointer(time.Date(2026, 11, 11, 9, 30, 0, 0, Shanghai()))},
		{Code: "000002", CoreScore: 50, LastLimitAt: timePointer(time.Date(2026, 11, 11, 9, 30, 0, 0, Shanghai()))},
	}, profiles, time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai()), nil, nil, ThemeUniverse{})
	if len(mainline) != 2 {
		t.Fatalf("expected both historical labels: %+v", mainline)
	}
	if math.Abs(mainline[0].Weight-mainline[1].Weight) > 1e-9 {
		t.Fatalf("historical label date must not change weight: %+v", mainline)
	}
}

func TestThemeMainlineUsesLastResealForFreshness(t *testing.T) {
	oldLimit := time.Date(2026, 11, 11, 9, 30, 0, 0, Shanghai())
	resealLimit := time.Date(2026, 11, 11, 13, 30, 0, 0, Shanghai())
	robot := ThemeTag{Code: "885517", Name: "机器人概念", Occurrences: 4, RecentOccurrences: 2}
	energy := ThemeTag{Code: "885431", Name: "新能源汽车", Occurrences: 4, RecentOccurrences: 2}
	profiles := map[string]ThemeStockProfile{
		"000001": {Code: "000001", Name: "旧方向甲", Tags: []ThemeTag{robot}},
		"000002": {Code: "000002", Name: "旧方向乙", Tags: []ThemeTag{robot}},
		"000003": {Code: "000003", Name: "新方向甲", Tags: []ThemeTag{energy}},
		"000004": {Code: "000004", Name: "新方向乙", Tags: []ThemeTag{energy}},
	}
	members := []TodayMember{
		{Code: "000001", CoreScore: 50, FirstLimitAt: &oldLimit, LastLimitAt: &oldLimit},
		{Code: "000002", CoreScore: 50, FirstLimitAt: &oldLimit, LastLimitAt: &oldLimit},
		{Code: "000003", CoreScore: 50, FirstLimitAt: &oldLimit, LastLimitAt: &resealLimit},
		{Code: "000004", CoreScore: 50, FirstLimitAt: &oldLimit, LastLimitAt: &resealLimit},
	}
	mainline := ComputeThemeMainline(members, profiles, time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai()), nil, nil, ThemeUniverse{})
	byCode := make(map[string]ThemeCluster, len(mainline))
	for _, theme := range mainline {
		byCode[theme.Code] = theme
	}
	oldTheme, oldExists := byCode[robot.Code]
	newTheme, newExists := byCode[energy.Code]
	if !oldExists || !newExists || oldTheme.Freshness >= newTheme.Freshness ||
		oldTheme.Weight >= newTheme.Weight {
		t.Fatalf("reseal freshness did not promote the newer direction: old=%+v new=%+v", oldTheme, newTheme)
	}
	if oldTheme.LastSealAt == nil || newTheme.LastSealAt == nil ||
		!oldTheme.LastSealAt.Equal(oldLimit) || !newTheme.LastSealAt.Equal(resealLimit) {
		t.Fatalf("last seal time was not preserved: old=%+v new=%+v", oldTheme, newTheme)
	}
}

func TestThemeFreshnessUsesSealedMemberBreadth(t *testing.T) {
	oldLimit := time.Date(2026, 11, 11, 9, 30, 0, 0, Shanghai())
	smallTag := ThemeTag{Code: "885001", Name: "小方向", Occurrences: 2, RecentOccurrences: 1}
	bigTag := ThemeTag{Code: "885002", Name: "大方向", Occurrences: 2, RecentOccurrences: 1}
	profiles := map[string]ThemeStockProfile{}
	members := []TodayMember{}
	for index := 0; index < 2; index++ {
		code := "00000" + string(rune('1'+index))
		profiles[code] = ThemeStockProfile{Code: code, Name: code, Tags: []ThemeTag{smallTag}}
		members = append(members, TodayMember{Code: code, CoreScore: 50, FirstLimitAt: &oldLimit, LastLimitAt: &oldLimit})
	}
	for index := 0; index < 8; index++ {
		code := "00001" + string(rune('0'+index))
		profiles[code] = ThemeStockProfile{Code: code, Name: code, Tags: []ThemeTag{bigTag}}
		members = append(members, TodayMember{Code: code, CoreScore: 50, FirstLimitAt: &oldLimit, LastLimitAt: &oldLimit})
	}
	mainline := ComputeThemeMainline(members, profiles, time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai()), nil, nil, ThemeUniverse{})
	byCode := make(map[string]ThemeCluster, len(mainline))
	for _, theme := range mainline {
		byCode[theme.Code] = theme
	}
	small, smallExists := byCode[smallTag.Code]
	big, bigExists := byCode[bigTag.Code]
	if !smallExists || !bigExists || big.MemberCount <= small.MemberCount ||
		big.Freshness <= small.Freshness {
		t.Fatalf("sealed member breadth did not damp freshness: small=%+v big=%+v", small, big)
	}
}

func TestThemeFreshnessSkipsLunchBreak(t *testing.T) {
	beforeLunch := time.Date(2026, 11, 11, 11, 25, 0, 0, Shanghai())
	afterLunch := time.Date(2026, 11, 11, 13, 5, 0, 0, Shanghai())
	freshness := themeFreshness(&beforeLunch, afterLunch, 2)
	base := math.Exp(-10.0 / 90.0)
	expected := base + (1-base)*(2.0/7.0)
	if math.Abs(freshness-expected) > 1e-9 {
		t.Fatalf("lunch break must not age the direction: got=%v want=%v", freshness, expected)
	}
}

func TestThemeMainlinePenalizesBrokenAndDownMembers(t *testing.T) {
	lastSeal := time.Date(2026, 11, 11, 13, 30, 0, 0, Shanghai())
	robot := ThemeTag{Code: "885517", Name: "机器人概念", Occurrences: 4, RecentOccurrences: 2}
	energy := ThemeTag{Code: "885431", Name: "新能源汽车", Occurrences: 4, RecentOccurrences: 2}
	profiles := map[string]ThemeStockProfile{
		"000001": {Code: "000001", Tags: []ThemeTag{robot}},
		"000002": {Code: "000002", Tags: []ThemeTag{robot}},
		"000003": {Code: "000003", Tags: []ThemeTag{energy}},
		"000004": {Code: "000004", Tags: []ThemeTag{energy}},
		"000011": {Code: "000011", Tags: []ThemeTag{robot}},
		"000012": {Code: "000012", Tags: []ThemeTag{energy}},
	}
	members := []TodayMember{
		{Code: "000001", CoreScore: 50, LastLimitAt: &lastSeal},
		{Code: "000002", CoreScore: 50, LastLimitAt: &lastSeal},
		{Code: "000003", CoreScore: 50, LastLimitAt: &lastSeal},
		{Code: "000004", CoreScore: 50, LastLimitAt: &lastSeal},
	}
	broken := []Event{{TradeDate: "2026-11-11", Code: "000011", Pool: PoolBroken}}
	down := []Event{{TradeDate: "2026-11-11", Code: "000012", Pool: PoolDown}}
	mainline := ComputeThemeMainline(
		members, profiles, time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai()), broken, down,
		ThemeUniverse{},
	)
	byCode := make(map[string]ThemeCluster, len(mainline))
	for _, theme := range mainline {
		byCode[theme.Code] = theme
	}
	robotTheme, robotExists := byCode[robot.Code]
	energyTheme, energyExists := byCode[energy.Code]
	if !robotExists || !energyExists {
		t.Fatalf("missing penalized themes: %+v", mainline)
	}
	if robotTheme.BrokenCount != 1 || robotTheme.DownCount != 0 ||
		energyTheme.BrokenCount != 0 || energyTheme.DownCount != 1 {
		t.Fatalf("side-pool counts were not attached: robot=%+v energy=%+v", robotTheme, energyTheme)
	}
	if math.Abs(robotTheme.SealQuality-0.8) > 1e-9 ||
		math.Abs(energyTheme.SealQuality-2.0/3.0) > 1e-9 ||
		robotTheme.SealQuality <= energyTheme.SealQuality {
		t.Fatalf("limit-down must be a stronger penalty than a broken board: robot=%+v energy=%+v", robotTheme, energyTheme)
	}
}

func timePointer(value time.Time) *time.Time {
	return &value
}

func fixedInt(value int) *int {
	return &value
}

func TestThemeMainlineMixedFallbackDoesNotBypassConcentrationPenalty(t *testing.T) {
	asOf := time.Date(2026, 11, 11, 14, 0, 0, 0, Shanghai())
	pureTag := ThemeTag{Code: "885001", Name: "纯THS方向", Source: ThemeSourceTHS, Occurrences: 3}
	mixedTHSTag := ThemeTag{Code: "885002", Name: "CPO概念", Source: ThemeSourceTHS, Occurrences: 3}
	mixedEMTag := ThemeTag{Code: "885002", Name: "CPO概念", Source: ThemeSourceEastmoneyConcept, Occurrences: 1}

	profiles := map[string]ThemeStockProfile{
		"000001": {Code: "000001", Tags: []ThemeTag{pureTag}},
		"000002": {Code: "000002", Tags: []ThemeTag{pureTag}},
		"000003": {Code: "000003", Tags: []ThemeTag{pureTag}},
		"000004": {Code: "000004", Tags: []ThemeTag{mixedTHSTag}},
		"000005": {Code: "000005", Tags: []ThemeTag{mixedTHSTag}},
		"688498": {Code: "688498", Tags: []ThemeTag{mixedEMTag}},
	}
	members := []TodayMember{
		{Code: "000001", LastLimitAt: &asOf},
		{Code: "000002", LastLimitAt: &asOf},
		{Code: "000003", LastLimitAt: &asOf},
		{Code: "000004", LastLimitAt: &asOf},
		{Code: "000005", LastLimitAt: &asOf},
		{Code: "688498", LastLimitAt: &asOf},
	}
	universe := ThemeUniverse{
		THS: ThemeUniverseScope{
			Size:            100,
			ThemeMembership: map[string]int{"885001": 25, "885002": 25},
		},
		SealedTHS: fixedInt(5),
	}
	mainline := ComputeThemeMainline(members, profiles, asOf, nil, nil, universe)
	if len(mainline) != 2 {
		t.Fatalf("expected 2 mainlines, got %+v", mainline)
	}
	byCode := map[string]ThemeCluster{}
	for _, cluster := range mainline {
		byCode[cluster.Code] = cluster
	}
	pure := byCode["885001"]
	mixed := byCode["885002"]
	if !mixed.ConcentrationAvailable || mixed.Concentration == nil {
		t.Fatalf("mixed cluster on THS theme must evaluate concentration against THS universe: %+v", mixed)
	}
	if mixed.Weight > pure.Weight+1e-9 {
		t.Fatalf("mixed fallback theme (%v) outscored equivalent pure THS theme (%v)", mixed.Weight, pure.Weight)
	}
}
