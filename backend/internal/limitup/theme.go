package limitup

import (
	"math"
	"sort"
	"time"

	"github.com/roiding/shadowflow/internal/thsfocus"
)

// BuildThemeAnalysis turns the accumulated THS theme labels into a
// stock-to-stock clustering view. It deliberately does not use Eastmoney
// industry/concept membership: the labels come from the historical limit-up
// chart categories and are therefore independent of the slower board taxonomy.
func BuildThemeAnalysis(centerCode string, profiles map[string]ThemeStockProfile, rows []ThemeCooccurrence, rawLinks []Link) ThemeAnalysis {
	center, ok := profiles[centerCode]
	if !ok {
		return ThemeAnalysis{Links: []ThemeLink{}, Profile: ThemeStockProfile{Code: centerCode, Tags: []ThemeTag{}}}
	}
	center.Tags = normaliseThemeTags(center.Tags)

	type peerAggregate struct {
		code   string
		name   string
		dates  map[string]struct{}
		themes map[string]ThemeTag
	}
	peers := make(map[string]*peerAggregate)
	for _, row := range rows {
		if row.PeerCode == "" || row.PeerCode == centerCode || row.TradeDate == "" {
			continue
		}
		peer := peers[row.PeerCode]
		if peer == nil {
			peer = &peerAggregate{
				code: row.PeerCode, name: row.PeerName,
				dates: make(map[string]struct{}), themes: make(map[string]ThemeTag),
			}
			peers[row.PeerCode] = peer
		}
		if peer.name == "" {
			peer.name = row.PeerName
		}
		peer.dates[row.TradeDate] = struct{}{}
		if _, exists := peer.themes[row.ThemeCode]; !exists {
			peer.themes[row.ThemeCode] = ThemeTag{Code: row.ThemeCode, Name: row.ThemeName}
		}
	}

	rawByCode := make(map[string]Link, len(rawLinks))
	for _, link := range rawLinks {
		rawByCode[link.Code] = link
	}

	themeDocumentFrequency := themeDocumentFrequency(profiles)
	centerWeights := themeVectorWeights(center.Tags, themeDocumentFrequency, len(profiles))
	links := make([]ThemeLink, 0, len(peers))
	for code, peer := range peers {
		peerProfile, hasProfile := profiles[code]
		peerTags := []ThemeTag(nil)
		if hasProfile {
			peerTags = normaliseThemeTags(peerProfile.Tags)
		}
		peerWeights := themeVectorWeights(peerTags, themeDocumentFrequency, len(profiles))

		sharedThemes := make([]ThemeTag, 0, len(peer.themes))
		for _, tag := range center.Tags {
			if _, shared := peer.themes[tag.Code]; shared {
				sharedThemes = append(sharedThemes, tag)
			}
		}
		sortThemeTags(sharedThemes)

		themeDays := len(peer.dates)
		peerLabelDays := 0
		if hasProfile {
			peerLabelDays = peerProfile.LabelDays
		}
		denominator := center.LabelDays + max(peerLabelDays, themeDays) - themeDays
		themeJaccard := 0.0
		if denominator > 0 {
			themeJaccard = float64(themeDays) / float64(denominator)
		}

		sharedDates := make([]string, 0, len(peer.dates))
		for date := range peer.dates {
			sharedDates = append(sharedDates, date)
		}
		sort.Sort(sort.Reverse(sort.StringSlice(sharedDates)))

		coSealDays := 0
		if raw, exists := rawByCode[code]; exists {
			coSealDays = raw.OverlapDays
		}
		if coSealDays < themeDays {
			// A shared theme day is itself a same-day sealed pair. The raw
			// link can be absent when the user's min_overlap threshold is
			// higher than this peer's raw co-seal count.
			coSealDays = themeDays
		}
		purity := 0.0
		if coSealDays > 0 {
			purity = float64(themeDays) / float64(coSealDays)
			if purity > 1 {
				purity = 1
			}
		}
		labelCoverage := 0.0
		if hasProfile && peerLabelDays > 0 {
			labelCoverage = float64(themeDays) / float64(peerLabelDays)
			if labelCoverage > 1 {
				labelCoverage = 1
			}
		}
		lastSharedDate := ""
		if len(sharedDates) > 0 {
			lastSharedDate = sharedDates[0]
		}
		links = append(links, ThemeLink{
			Code: code, Name: peer.name, SharedThemes: sharedThemes,
			ThemeDays: themeDays, ThemeJaccard: themeJaccard,
			ThemeSimilarity: cosineSimilarity(centerWeights, peerWeights),
			ThemePurity:     purity, LabelCoverage: labelCoverage,
			CoSealDays: coSealDays, LastSharedDate: lastSharedDate,
			SharedDates: sharedDates,
		})
	}
	sort.SliceStable(links, func(left, right int) bool {
		if links[left].ThemeDays != links[right].ThemeDays {
			return links[left].ThemeDays > links[right].ThemeDays
		}
		if links[left].ThemeSimilarity != links[right].ThemeSimilarity {
			return links[left].ThemeSimilarity > links[right].ThemeSimilarity
		}
		if links[left].CoSealDays != links[right].CoSealDays {
			return links[left].CoSealDays > links[right].CoSealDays
		}
		return links[left].Code < links[right].Code
	})
	center.LabelDays = max(center.LabelDays, 0)
	return ThemeAnalysis{Profile: center, Links: links, TotalLinks: len(links), LabelDays: center.LabelDays}
}

type themePenalty struct {
	brokenCodes map[string]struct{}
	downCodes   map[string]struct{}
}

// ComputeThemeMainline finds themes shared by at least two currently sealed
// members and scores each direction on a fixed range:
//
//	M = n/(n+3) · max(0,(n−e)/(n+e)) · n/(n+0.5b+d) · freshness
//
// e = S·m/U inside the labeled universe that shares the theme's source. The
// strength is never divided by the strongest direction of the same snapshot:
// a single weak or decaying mainline keeps its absolute weakness instead of
// being renormalised back to one. Unclassified buckets are excluded. Broken
// and limit-down members are separate live evidence: they reduce the theme's
// seal quality without changing its sealed membership.
func ComputeThemeMainline(
	members []TodayMember,
	profiles map[string]ThemeStockProfile,
	asOf time.Time,
	brokenEvents []Event,
	downEvents []Event,
	universe ThemeUniverse,
) []ThemeCluster {
	if len(members) == 0 || len(profiles) == 0 {
		return []ThemeCluster{}
	}
	type sourceScopedTheme struct {
		source string
		code   string
	}
	type aggregate struct {
		code                   string
		name                   string
		memberCodes            map[string]struct{}
		sources                map[string]struct{}
		weight                 float64
		lastSealAt             *time.Time
		penalty                *themePenalty
		brokenCount            int
		downCount              int
		freshness              float64
		sealQuality            float64
		expected               *float64
		concentration          *float64
		concentrationAvailable bool
		concentrationSource    string
	}
	sealedCodes := make(map[string]struct{}, len(members))
	for _, member := range members {
		sealedCodes[member.Code] = struct{}{}
	}
	penaltyByTheme := buildThemePenalties(profiles, sealedCodes, brokenEvents, downEvents)
	byTheme := make(map[string]*aggregate)
	for _, member := range members {
		profile, exists := profiles[member.Code]
		if !exists {
			continue
		}
		seen := make(map[sourceScopedTheme]struct{}, len(profile.Tags))
		for _, tag := range normaliseThemeTags(profile.Tags) {
			source := themeUniverseSource(tag)
			scoped := sourceScopedTheme{source: source, code: tag.Code}
			if _, duplicate := seen[scoped]; duplicate {
				continue
			}
			seen[scoped] = struct{}{}
			item := byTheme[tag.Code]
			if item == nil {
				item = &aggregate{
					code: tag.Code, name: tag.Name,
					memberCodes: make(map[string]struct{}),
					sources:     make(map[string]struct{}),
					penalty:     penaltyByTheme[tag.Code],
				}
				byTheme[tag.Code] = item
			}
			item.memberCodes[member.Code] = struct{}{}
			item.sources[source] = struct{}{}
			if item.concentrationSource == "" {
				item.concentrationSource = source
			}
			lastSealAt := member.LastLimitAt
			if lastSealAt == nil {
				lastSealAt = member.FirstLimitAt
			}
			if lastSealAt != nil && (item.lastSealAt == nil || lastSealAt.After(*item.lastSealAt)) {
				value := *lastSealAt
				item.lastSealAt = &value
			}
		}
	}
	list := make([]aggregate, 0, len(byTheme))
	for _, item := range byTheme {
		// A label carried by only one sealed stock is not a shared theme,
		// even when that stock is the strongest stock in the pool.
		if len(item.memberCodes) < 2 {
			continue
		}
		list = append(list, *item)
	}
	if len(list) == 0 {
		return []ThemeCluster{}
	}
	for index := range list {
		if list[index].penalty != nil {
			list[index].downCount = len(list[index].penalty.downCodes)
			for code := range list[index].penalty.brokenCodes {
				if _, isDown := list[index].penalty.downCodes[code]; !isDown {
					list[index].brokenCount++
				}
			}
		}
		list[index].freshness = themeFreshness(
			list[index].lastSealAt, asOf, len(list[index].memberCodes),
		)
		list[index].sealQuality = themeSealQuality(
			len(list[index].memberCodes), list[index].brokenCount, list[index].downCount,
		)
		memberCount := float64(len(list[index].memberCodes))
		strength := memberCount / (memberCount + 3)
		source := list[index].concentrationSource
		sealedEligible := 0
		eligibleKnown := false
		if len(list[index].sources) > 1 {
			source = ""
			if _, inTHS := universe.THS.ThemeMembership[list[index].code]; inTHS &&
				universe.THS.Size > 0 && universe.SealedTHS != nil {
				source = ThemeSourceTHS
				nonTHSMembers := countNonTHSClusterMembers(list[index].memberCodes, profiles)
				sealedEligible = max(*universe.SealedTHS, len(list[index].memberCodes))
				if withFallback := *universe.SealedTHS + nonTHSMembers; withFallback <= len(members) && withFallback > sealedEligible {
					sealedEligible = withFallback
				}
				eligibleKnown = true
			} else if universe.Board != nil && universe.Board.Size > 0 && universe.SealedBoard != nil {
				if _, inBoard := universe.Board.ThemeMembership[list[index].code]; inBoard {
					source = ThemeSourceEastmoneyConcept
					sealedEligible = max(*universe.SealedBoard, len(list[index].memberCodes))
					eligibleKnown = true
				}
			}
		} else if source != "" {
			if source == ThemeSourceTHS && universe.SealedTHS != nil {
				sealedEligible = *universe.SealedTHS
				eligibleKnown = true
			} else if source != ThemeSourceTHS && universe.SealedBoard != nil {
				sealedEligible = *universe.SealedBoard
				eligibleKnown = true
			}
		}
		expected, concentration, available := (*float64)(nil), (*float64)(nil), false
		if eligibleKnown {
			expected, concentration, available = themeConcentrationForSource(
				list[index].code, memberCount, sealedEligible, source, themeUniverseScope(universe, source),
			)
		}
		if source != "" && !eligibleKnown {
			expected, concentration, available = nil, nil, false
		} else if source != "" && sealedEligible == 0 {
			zero := 0.0
			expected, concentration, available = &zero, &zero, true
		}
		list[index].expected = expected
		list[index].concentration = concentration
		list[index].concentrationAvailable = available
		if available {
			strength *= *concentration
		}
		strength *= list[index].sealQuality
		strength *= list[index].freshness
		list[index].weight = clamp01(strength)
	}
	sort.Slice(list, func(left, right int) bool {
		if list[left].weight != list[right].weight {
			return list[left].weight > list[right].weight
		}
		if len(list[left].memberCodes) != len(list[right].memberCodes) {
			return len(list[left].memberCodes) > len(list[right].memberCodes)
		}
		return list[left].code < list[right].code
	})
	result := make([]ThemeCluster, 0, len(list))
	for _, item := range list {
		memberCodes := make([]string, 0, len(item.memberCodes))
		for code := range item.memberCodes {
			memberCodes = append(memberCodes, code)
		}
		sort.Strings(memberCodes)
		result = append(result, ThemeCluster{
			Code: item.code, Name: item.name, MemberCount: len(memberCodes),
			Weight: item.weight, Sources: sortedThemeSources(item.sources),
			Freshness: item.freshness, SealQuality: item.sealQuality,
			ExpectedSealCount: item.expected, Concentration: item.concentration,
			ConcentrationAvailable: item.concentrationAvailable,
			LastSealAt:             item.lastSealAt, BrokenCount: item.brokenCount, DownCount: item.downCount,
			MemberCodes: memberCodes,
		})
	}
	return result
}

func countNonTHSClusterMembers(memberCodes map[string]struct{}, profiles map[string]ThemeStockProfile) int {
	nonTHS := 0
	for code := range memberCodes {
		profile, exists := profiles[code]
		if !exists {
			nonTHS++
			continue
		}
		hasTHS := false
		for _, tag := range normaliseThemeTags(profile.Tags) {
			if tag.Source == "" || tag.Source == ThemeSourceTHS {
				hasTHS = true
				break
			}
		}
		if !hasTHS {
			nonTHS++
		}
	}
	return nonTHS
}

// themeConcentration evaluates (n−e)/(n+e) with e = S·m/U on the labeled
// universe that shares the theme's source family. THS labels and Eastmoney
// board fallbacks keep separate universes so U, m and S always belong to the
// same cross-section. ok=false means the concentration term could not be
// evaluated honestly; callers must disclose that instead of inventing a value.
func themeConcentration(
	themeCode string, sealedCount float64, sealedEligible int, universe ThemeUniverse,
) (expected *float64, concentration *float64, ok bool) {
	if universe.Board != nil {
		if expected, concentration, ok := themeConcentrationForSource(
			themeCode, sealedCount, sealedEligible, ThemeSourceEastmoneyConcept, *universe.Board,
		); ok {
			return expected, concentration, ok
		}
		if expected, concentration, ok := themeConcentrationForSource(
			themeCode, sealedCount, sealedEligible, ThemeSourceEastmoneyIndustry, *universe.Board,
		); ok {
			return expected, concentration, ok
		}
	}
	return themeConcentrationForSource(themeCode, sealedCount, sealedEligible, ThemeSourceTHS, universe.THS)
}

func themeUniverseScope(universe ThemeUniverse, source string) ThemeUniverseScope {
	if source == ThemeSourceEastmoneyConcept || source == ThemeSourceEastmoneyIndustry {
		if universe.Board != nil {
			return *universe.Board
		}
		return ThemeUniverseScope{}
	}
	return universe.THS
}

func themeUniverseSource(tag ThemeTag) string {
	switch tag.Source {
	case "", ThemeSourceTHS:
		return ThemeSourceTHS
	case ThemeSourceEastmoneyConcept, ThemeSourceEastmoneyIndustry:
		return tag.Source
	default:
		return tag.Source
	}
}

func themeConcentrationForSource(
	themeCode string, sealedCount float64, sealedLabeled int, source string, scope ThemeUniverseScope,
) (*float64, *float64, bool) {
	if source == "" || scope.Size <= 0 {
		return nil, nil, false
	}
	membership, exists := scope.ThemeMembership[themeCode]
	if !exists {
		return nil, nil, false
	}
	expectedCount := float64(sealedLabeled) * float64(membership) / float64(scope.Size)
	if expectedCount < 0 {
		expectedCount = 0
	}
	value := (sealedCount - expectedCount) / (sealedCount + expectedCount)
	concentrationValue := clamp01(value)
	return &expectedCount, &concentrationValue, true
}

func sortedThemeSources(sources map[string]struct{}) []string {
	result := make([]string, 0, len(sources))
	for source := range sources {
		result = append(result, source)
	}
	sort.Strings(result)
	return result
}

func buildThemePenalties(
	profiles map[string]ThemeStockProfile,
	sealedCodes map[string]struct{},
	brokenEvents, downEvents []Event,
) map[string]*themePenalty {
	result := make(map[string]*themePenalty)
	add := func(events []Event, isDown bool) {
		for _, event := range events {
			if _, sealed := sealedCodes[event.Code]; sealed {
				continue
			}
			profile, exists := profiles[event.Code]
			if !exists {
				continue
			}
			seen := make(map[string]struct{}, len(profile.Tags))
			for _, tag := range normaliseThemeTags(profile.Tags) {
				if _, duplicate := seen[tag.Code]; duplicate {
					continue
				}
				seen[tag.Code] = struct{}{}
				item := result[tag.Code]
				if item == nil {
					item = &themePenalty{
						brokenCodes: make(map[string]struct{}),
						downCodes:   make(map[string]struct{}),
					}
					result[tag.Code] = item
				}
				if isDown {
					item.downCodes[event.Code] = struct{}{}
				} else {
					item.brokenCodes[event.Code] = struct{}{}
				}
			}
		}
	}
	add(brokenEvents, false)
	add(downEvents, true)
	return result
}

func themeFreshness(lastSealAt *time.Time, asOf time.Time, memberCount int) float64 {
	if lastSealAt == nil || asOf.IsZero() {
		return 1
	}
	ageMinutes := intradayElapsedMinutes(*lastSealAt, asOf)
	if ageMinutes <= 0 {
		return 1
	}
	// Use the latest reseal time, not the first touch. A stock that opened and
	// resealed refreshes the direction. Lunch break is excluded from the age
	// because no new limit-up can occur while the market is closed. The
	// breadth buffer uses only currently sealed members sharing this theme,
	// never the whole market or unsealed constituents.
	baseDecay := math.Exp(-ageMinutes / 90)
	breadth := float64(max(0, memberCount)) / float64(max(1, memberCount)+5)
	return clamp01(baseDecay + (1-baseDecay)*breadth)
}

func intradayElapsedMinutes(start, end time.Time) float64 {
	start, end = start.In(Shanghai()), end.In(Shanghai())
	if !end.After(start) {
		return 0
	}
	if start.Format("2006-01-02") != end.Format("2006-01-02") {
		return end.Sub(start).Minutes()
	}
	total := 0.0
	for _, session := range [][2]int{{9*60 + 30, 11*60 + 30}, {13 * 60, 15 * 60}} {
		sessionStart := time.Date(start.Year(), start.Month(), start.Day(), session[0]/60, session[0]%60, 0, 0, Shanghai())
		sessionEnd := time.Date(start.Year(), start.Month(), start.Day(), session[1]/60, session[1]%60, 0, 0, Shanghai())
		if start.After(sessionStart) {
			sessionStart = start
		}
		if end.Before(sessionEnd) {
			sessionEnd = end
		}
		if sessionEnd.After(sessionStart) {
			total += sessionEnd.Sub(sessionStart).Minutes()
		}
	}
	return total
}

func themeSealQuality(sealedCount, brokenCount, downCount int) float64 {
	if sealedCount <= 0 {
		return 0
	}
	// A broken board is a partial loss of a seal; a limit-down is a full loss
	// and therefore receives twice the penalty weight. This ratio is bounded
	// in [0,1]: one broken board among many sealed members is less destructive
	// than one among a small cluster, while freshness still has no breadth
	// exemption.
	penalty := 0.5*float64(max(0, brokenCount)) + float64(max(0, downCount))
	return clamp01(float64(sealedCount) / (float64(sealedCount) + penalty))
}

type memberThemeAffinity struct {
	neighbors int
	strength  float64
}

// computeMemberThemeAffinity measures how strongly each sealed member is
// connected to the other sealed members through accumulated THS labels. It is
// independent of the raw same-day co-seal graph, so a theme cluster can still
// surface a core when the stocks have not historically sealed on the same day.
func computeMemberThemeAffinity(members []TodayMember, profiles map[string]ThemeStockProfile) map[string]memberThemeAffinity {
	result := make(map[string]memberThemeAffinity, len(members))
	if len(members) < 2 || len(profiles) == 0 {
		return result
	}
	documentFrequency := themeDocumentFrequency(profiles)
	weights := make(map[string]map[string]float64, len(members))
	for _, member := range members {
		profile, exists := profiles[member.Code]
		if !exists {
			result[member.Code] = memberThemeAffinity{}
			continue
		}
		byTheme := make(map[string]float64)
		for _, tag := range normaliseThemeTags(profile.Tags) {
			byTheme[tag.Code] = themeTagWeight(tag, documentFrequency, len(profiles))
		}
		weights[member.Code] = byTheme
		result[member.Code] = memberThemeAffinity{}
	}
	for leftIndex := 0; leftIndex < len(members); leftIndex++ {
		left := members[leftIndex].Code
		leftWeights := weights[left]
		if len(leftWeights) == 0 {
			continue
		}
		for rightIndex := leftIndex + 1; rightIndex < len(members); rightIndex++ {
			right := members[rightIndex].Code
			rightWeights := weights[right]
			if len(rightWeights) == 0 {
				continue
			}
			sharedWeight := 0.0
			smaller, larger := leftWeights, rightWeights
			if len(smaller) > len(larger) {
				smaller, larger = larger, smaller
			}
			for themeCode, weight := range smaller {
				if _, shared := larger[themeCode]; shared {
					sharedWeight += weight
				}
			}
			if sharedWeight <= 0 {
				continue
			}
			leftAffinity := result[left]
			leftAffinity.neighbors++
			leftAffinity.strength += sharedWeight
			result[left] = leftAffinity
			rightAffinity := result[right]
			rightAffinity.neighbors++
			rightAffinity.strength += sharedWeight
			result[right] = rightAffinity
		}
	}
	return result
}

func topThemeTags(tags []ThemeTag, limit int) []ThemeTag {
	result := normaliseThemeTags(tags)
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}
	return result
}

func todayMaxFit(fits []themeFit) float64 {
	maximum := 0.0
	for _, fit := range fits {
		maximum = math.Max(maximum, fit.Fit)
	}
	return maximum
}

type themeFit struct {
	Cluster ThemeCluster
	Tag     ThemeTag
	Fit     float64
}

func candidateThemeFits(tags []ThemeTag, mainline []ThemeCluster) []themeFit {
	tags = normaliseThemeTags(tags)
	if len(tags) == 0 || len(mainline) == 0 {
		return []themeFit{}
	}
	clusters := make(map[string]ThemeCluster, len(mainline))
	for _, cluster := range mainline {
		clusters[cluster.Code] = cluster
	}
	seen := make(map[string]struct{}, len(tags))
	fits := make([]themeFit, 0, len(tags))
	for _, tag := range tags {
		cluster, exists := clusters[tag.Code]
		if !exists {
			continue
		}
		if _, duplicate := seen[tag.Code]; duplicate {
			continue
		}
		seen[tag.Code] = struct{}{}
		// Fit carries the direction strength M. The label's historical
		// frequency must not scale membership: one archived attribution
		// establishes the same membership as twenty.
		fit := clamp01(cluster.Weight)
		if fit <= 0 {
			continue
		}
		fits = append(fits, themeFit{Cluster: cluster, Tag: tag, Fit: fit})
	}
	sort.SliceStable(fits, func(left, right int) bool {
		if fits[left].Fit != fits[right].Fit {
			return fits[left].Fit > fits[right].Fit
		}
		if fits[left].Tag.Occurrences != fits[right].Tag.Occurrences {
			return fits[left].Tag.Occurrences > fits[right].Tag.Occurrences
		}
		return fits[left].Tag.Code < fits[right].Tag.Code
	})
	return fits
}

func themeTagsFromFits(fits []themeFit, limit int) []ThemeTag {
	if limit <= 0 {
		limit = len(fits)
	}
	if len(fits) > limit {
		fits = fits[:limit]
	}
	tags := make([]ThemeTag, 0, len(fits))
	for _, fit := range fits {
		tags = append(tags, fit.Tag)
	}
	return tags
}

// applyTodayThemeProfiles blends the historical THS cluster score into the
// existing co-seal candidate score and adds theme-only candidates that have no
// direct co-seal edge with today's members. The latter remain explicitly
// separate through their zero EffectiveLinks/Strength fields.
func applyTodayThemeProfiles(
	candidates []TodayCandidate,
	mainline []ThemeCluster,
	profiles map[string]ThemeStockProfile,
	members map[string]Event,
	allSealDates, allTouchDates map[string]map[string]struct{},
	lastSealDate map[string]string,
	candidatePairs map[string]*todayPair,
	minOverlap int,
) []TodayCandidate {
	byCode := make(map[string]int, len(candidates))
	for index := range candidates {
		byCode[candidates[index].Code] = index
		profile, exists := profiles[candidates[index].Code]
		fits, matched := []themeFit{}, []ThemeTag{}
		if exists {
			fits = candidateThemeFits(profile.Tags, mainline)
			matched = themeTagsFromFits(fits, 5)
			if len(matched) == 0 {
				matched = topThemeTags(profile.Tags, 3)
			}
		}
		candidates[index].themeFits = fits
		candidates[index].ThemeScore = todayMaxFit(fits)
		candidates[index].ThemeTags = matched
	}
	for code, profile := range profiles {
		if _, sealed := members[code]; sealed {
			continue
		}
		if _, exists := byCode[code]; exists {
			continue
		}
		fits := candidateThemeFits(profile.Tags, mainline)
		matched := themeTagsFromFits(fits, 5)
		if len(fits) == 0 || len(matched) == 0 {
			continue
		}
		sealDays := len(allSealDates[code])
		touchDays := len(allTouchDates[code])
		var links []candidateRawLink
		for memberCode := range members {
			key := code + ":" + memberCode
			if pair := candidatePairs[key]; pair != nil && pair.overlap >= minOverlap {
				links = append(links, candidateRawLink{
					memberCode: memberCode, overlap: pair.overlap, heat: pair.heat,
					dates: append([]string(nil), pair.dates...),
				})
			}
		}
		candidates = append(candidates, TodayCandidate{
			Code: code, Name: profile.Name, MarketType: profile.MarketType,
			SealDays:     sealDays,
			TouchDays:    touchDays,
			LastSealDate: lastSealDate[code],
			ThemeScore:   todayMaxFit(fits), ThemeTags: matched,
			themeFits: fits,
			Themes:    []ThemeRef{}, TopLinks: []CandidateLink{},
			EffectiveLinks: len(links),
			Coverage:       float64(len(links)) / float64(max(1, len(members))),
			RiskFlags:      []string{},
		})
	}
	return candidates
}

func themeDocumentFrequency(profiles map[string]ThemeStockProfile) map[string]int {
	result := make(map[string]int)
	for _, profile := range profiles {
		seen := make(map[string]struct{}, len(profile.Tags))
		for _, tag := range normaliseThemeTags(profile.Tags) {
			if tag.Source == ThemeSourceEastmoneyConcept || tag.Source == ThemeSourceEastmoneyIndustry {
				continue
			}
			if _, duplicate := seen[tag.Code]; duplicate {
				continue
			}
			seen[tag.Code] = struct{}{}
			result[tag.Code]++
		}
	}
	return result
}

func themeTagWeight(tag ThemeTag, documentFrequency map[string]int, documents int) float64 {
	if tag.weight > 0 {
		return tag.weight
	}
	return themeIDF(tag.Code, documentFrequency, documents)
}

func themeIDF(code string, documentFrequency map[string]int, documents int) float64 {
	if documents <= 0 {
		return 1
	}
	return math.Log(float64(1+documents)/float64(1+documentFrequency[code])) + 1
}

func themeVectorWeights(tags []ThemeTag, documentFrequency map[string]int, documents int) map[string]float64 {
	result := make(map[string]float64, len(tags))
	for _, tag := range tags {
		if tag.Code == "" || tag.Occurrences <= 0 {
			continue
		}
		result[tag.Code] = float64(tag.Occurrences) * themeIDF(tag.Code, documentFrequency, documents)
	}
	return result
}

func cosineSimilarity(left, right map[string]float64) float64 {
	if len(left) == 0 || len(right) == 0 {
		return 0
	}
	dot := 0.0
	for code, leftValue := range left {
		if rightValue, exists := right[code]; exists {
			dot += leftValue * rightValue
		}
	}
	leftNorm, rightNorm := 0.0, 0.0
	for _, value := range left {
		leftNorm += value * value
	}
	for _, value := range right {
		rightNorm += value * value
	}
	if leftNorm == 0 || rightNorm == 0 {
		return 0
	}
	return dot / math.Sqrt(leftNorm*rightNorm)
}

func normaliseThemeTags(tags []ThemeTag) []ThemeTag {
	byCode := make(map[string]ThemeTag, len(tags))
	for _, tag := range tags {
		if tag.Code == "" || tag.Name == "" || isUnclassifiedThemeName(tag.Name) {
			continue
		}
		existing, exists := byCode[tag.Code]
		if !exists {
			byCode[tag.Code] = tag
			continue
		}
		existing.Occurrences += tag.Occurrences
		if tag.weight > existing.weight {
			existing.weight = tag.weight
		}
		if tag.RecentOccurrences > existing.RecentOccurrences {
			existing.RecentOccurrences = tag.RecentOccurrences
		}
		if existing.Source == "" && tag.Source != "" {
			existing.Source = tag.Source
		}
		if existing.FirstDate == "" || (tag.FirstDate != "" && tag.FirstDate < existing.FirstDate) {
			existing.FirstDate = tag.FirstDate
		}
		if tag.LastDate > existing.LastDate {
			existing.LastDate = tag.LastDate
			existing.Name = tag.Name
		}
		byCode[tag.Code] = existing
	}
	result := make([]ThemeTag, 0, len(byCode))
	for _, tag := range byCode {
		result = append(result, tag)
	}
	sortThemeTags(result)
	return result
}

func isUnclassifiedThemeName(name string) bool {
	return thsfocus.IsUncategorizedThemeName(name)
}

func sortThemeTags(tags []ThemeTag) {
	sort.SliceStable(tags, func(left, right int) bool {
		if tags[left].weight != tags[right].weight {
			return tags[left].weight > tags[right].weight
		}
		if tags[left].Occurrences != tags[right].Occurrences {
			return tags[left].Occurrences > tags[right].Occurrences
		}
		if tags[left].LastDate != tags[right].LastDate {
			return tags[left].LastDate > tags[right].LastDate
		}
		return tags[left].Code < tags[right].Code
	})
}
