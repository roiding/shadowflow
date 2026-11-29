package limitup

import "time"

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
	// A nil quote map means the upstream read failed. That is distinct from a
	// successful batch with no rows, which is a partial display result.
	base.LiveUnavailable = quotes == nil
	var latest time.Time
	attach := func(candidates []TodayCandidate) {
		for index := range candidates {
			candidate := &candidates[index]
			if populated := populateLiveCandidate(candidate, quotes); populated {
				candidate.LiveAvailable = true
			}
			candidate.DarkMoney = nil
			candidate.DarkMoneyPct = nil
			candidate.darkMoneyAvailable = false
			candidate.RiskFlags = []string{}
			if !candidate.LiveAvailable {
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
