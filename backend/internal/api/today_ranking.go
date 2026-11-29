package api

import (
	"context"

	"github.com/roiding/shadowflow/internal/limitup"
)

// attachTodayDisplayQuotes is the entire upstream quote budget of the
// today-core endpoint: one ordinary batch read for the final Top N only. The
// local ranking was already final, so a quote failure or a missing quote can
// only degrade the display status — it never changes a score or an order, and
// dark money is never requested on this path.
func (server *Server) attachTodayDisplayQuotes(
	ctx context.Context,
	result limitup.TodayNetwork,
) (limitup.TodayNetwork, string, int) {
	if server.limitUpQuotes == nil {
		return result, "disabled", 0
	}
	if len(result.Candidates) == 0 {
		return result, "empty", 0
	}
	// Defense in depth: the endpoint must only ever pay quotes for the final
	// Top N. If a caller hands in a wider list, the candidate limit still
	// caps the batch instead of leaking the full universe into upstream reads.
	if result.CandidateLimit > 0 && len(result.Candidates) > result.CandidateLimit {
		result.Candidates = result.Candidates[:result.CandidateLimit]
	}
	codes := make([]string, 0, len(result.Candidates))
	for _, candidate := range result.Candidates {
		codes = append(codes, candidate.Code)
	}
	quotes, err := server.limitUpQuotes.ReadLiveQuotes(ctx, codes)
	if err != nil {
		server.logger.Warn("today-core display quotes unavailable", "error", err, "requested", len(codes))
		result.LiveUnavailable = true
		return result, "failed", len(codes)
	}
	result = limitup.AttachTodayDisplayQuotes(result, quotes)
	status := "ready"
	if result.LiveUnavailable {
		status = "partial"
	}
	return result, status, len(codes)
}
