package limitup

import "time"

type resolvedQuoteDisplay struct {
	available        bool
	limitRatio       float64
	changePercent    *float64
	turnoverRate     *float64
	distanceToLimit  *float64
	quoteFetchedAt   time.Time
	listingDate      string
	touchedLimit     bool
	volumeRatio      *float64
	mainNetInflow    *float64
	mainNetInflowPct *float64
	turnoverAmount   *float64
}

// AttachTodayDisplayQuotes fills display-only quote fields for the final
// ranked candidates. The score and the order were finalised by the local
// ranking; a missing or failing quote can therefore degrade the display but
// never change a rank. It returns the observed quote timestamp when at least
// one candidate received a live quote.
func AttachTodayDisplayQuotes(
	base TodayNetwork,
	quotes map[string]LiveQuote,
) TodayNetwork {
	if quotes == nil {
		return base
	}
	base.LiveCandidate = true
	base.LiveUnavailable = false
	requestedCodes := make(map[string]struct{}, len(base.Candidates))
	for _, candidate := range base.Candidates {
		requestedCodes[candidate.Code] = struct{}{}
	}
	resolvedByCode := make(map[string]resolvedQuoteDisplay, len(base.Candidates))
	var latest time.Time
	attach := func(candidates []TodayCandidate) {
		for index := range candidates {
			candidate := &candidates[index]
			resolved, seen := resolvedByCode[candidate.Code]
			if !seen {
				probe := TodayCandidate{Code: candidate.Code, Name: candidate.Name, LimitRatio: candidate.LimitRatio}
				ok := populateLiveCandidate(&probe, quotes)
				resolved = resolvedQuoteDisplay{
					available:        ok,
					limitRatio:       probe.LimitRatio,
					changePercent:    probe.ChangePercent,
					turnoverRate:     probe.TurnoverRate,
					distanceToLimit:  probe.DistanceToLimit,
					quoteFetchedAt:   probe.quoteFetchedAt,
					listingDate:      probe.listingDate,
					touchedLimit:     probe.TouchedLimit,
					volumeRatio:      probe.VolumeRatio,
					mainNetInflow:    probe.MainNetInflow,
					mainNetInflowPct: probe.MainNetInflowPct,
					turnoverAmount:   probe.TurnoverAmount,
				}
				resolvedByCode[candidate.Code] = resolved
			}
			if resolved.available {
				candidate.LiveAvailable = true
				candidate.LimitRatio = resolved.limitRatio
				candidate.ChangePercent = resolved.changePercent
				candidate.TurnoverRate = resolved.turnoverRate
				candidate.DistanceToLimit = resolved.distanceToLimit
				candidate.quoteFetchedAt = resolved.quoteFetchedAt
				candidate.listingDate = resolved.listingDate
				candidate.TouchedLimit = resolved.touchedLimit
				candidate.VolumeRatio = resolved.volumeRatio
				candidate.MainNetInflow = resolved.mainNetInflow
				candidate.MainNetInflowPct = resolved.mainNetInflowPct
				candidate.TurnoverAmount = resolved.turnoverAmount
			} else {
				candidate.LiveAvailable = false
			}
			resetDeprecatedCandidateMetrics(candidate)
			candidate.RiskFlags = []string{}
			if _, requested := requestedCodes[candidate.Code]; requested && !candidate.LiveAvailable {
				candidate.RiskFlags = append(candidate.RiskFlags, "未取得盘中行情")
			}
			risk := candidateRiskScore(candidate)
			candidate.RiskScore = risk.score
			candidate.RiskPenalty = (1 - risk.score) * 100
			candidate.RiskFlags = append(candidate.RiskFlags, risk.flags...)
			if candidate.LiveAvailable && candidate.quoteFetchedAt.After(latest) {
				latest = candidate.quoteFetchedAt
			}
		}
	}
	attach(base.Candidates)
	for index := range base.MainlineCandidates {
		attach(base.MainlineCandidates[index].Candidates)
	}
	for _, candidate := range base.Candidates {
		if !candidate.LiveAvailable {
			base.LiveUnavailable = true
			break
		}
	}
	base.QuoteFetchedAt = nil
	if !latest.IsZero() {
		value := latest
		base.QuoteFetchedAt = &value
	}
	return base
}
