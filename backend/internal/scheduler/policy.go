package scheduler

import (
	"strings"
	"time"
)

type jobPolicy struct {
	timeout     time.Duration
	maxAttempts int
	retryAfter  time.Duration
}

func policyFor(kind string) jobPolicy {
	if strings.HasPrefix(kind, "proxy-prewarm-") {
		return jobPolicy{timeout: 8 * time.Minute, maxAttempts: 2, retryAfter: time.Minute}
	}
	switch kind {
	case "minute":
		return jobPolicy{timeout: 50 * time.Second, maxAttempts: 2, retryAfter: 15 * time.Second}
	case "end-of-day":
		// The whole-day fallback runs CollectEndOfDay, which executes the
		// industry, concept and stock parts serially; its budget must cover
		// the sum of the per-part budgets below plus slack. Keep this in sync
		// with the 90-minute budget used by cmd/collect for the same call.
		return jobPolicy{timeout: 90 * time.Minute, maxAttempts: 5, retryAfter: time.Minute}
	case "end-of-day-industry", "end-of-day-concept":
		return jobPolicy{timeout: 15 * time.Minute, maxAttempts: 5, retryAfter: time.Minute}
	case "end-of-day-stock":
		return jobPolicy{timeout: 30 * time.Minute, maxAttempts: 5, retryAfter: time.Minute}
	case "end-of-day-events":
		return jobPolicy{timeout: 10 * time.Minute, maxAttempts: 3, retryAfter: time.Minute}
	case "ths-focus":
		return jobPolicy{timeout: 10 * time.Minute, maxAttempts: 3, retryAfter: time.Minute}
	case "ths-account-data":
		// The dataset fans out over the day's limit-up archive in batches of
		// 20 identities; budget covers a full archive with slack for retries.
		return jobPolicy{timeout: 10 * time.Minute, maxAttempts: 3, retryAfter: time.Minute}
	case "stock-kline":
		return jobPolicy{timeout: 90 * time.Minute, maxAttempts: 4, retryAfter: 5 * time.Minute}
	case "weekly-kline":
		return jobPolicy{timeout: 6 * time.Hour, maxAttempts: 3, retryAfter: 30 * time.Minute}
	case "relations":
		// One persistent daily job retries throughout the day's closed-market
		// windows. A 30-minute cooldown bounds even immediate failures below
		// 48 attempts; success ends the job and checkpoints avoid full rescans.
		return jobPolicy{timeout: 45 * time.Minute, maxAttempts: 48, retryAfter: 30 * time.Minute}
	case "cleanup", "maintenance":
		return jobPolicy{timeout: 2 * time.Minute, maxAttempts: 2, retryAfter: time.Minute}
	case "storage-archive":
		return jobPolicy{timeout: 90 * time.Minute, maxAttempts: 3, retryAfter: 10 * time.Minute}
	case "startup-recovery":
		return jobPolicy{timeout: 105 * time.Minute, maxAttempts: 1}
	default:
		return jobPolicy{timeout: time.Minute, maxAttempts: 1}
	}
}
