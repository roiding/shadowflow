package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

var errDependencyUnavailable = errors.New("scheduled job dependency is unavailable")
var errRelationWindowClosed = errors.New("automatic relation synchronization waits for a closed-market window")
var errRelationDateClosed = errors.New("relation synchronization cannot run outside its Shanghai observation date")
var errLegacyRelationJob = errors.New("legacy relation invitation is replaced by the persistent daily job")
var errPrewarmWindowClosed = errors.New("scheduled proxy prewarm task is outside its valid execution window")

type collectorService interface {
	CollectBoards(context.Context, time.Time) error
	CollectEndOfDay(context.Context, time.Time) error
	CollectStockKlines(context.Context, time.Time) error
	CleanupArchivedIntraday(context.Context, string) error
	Maintain(context.Context, time.Time, int, int) (repository.MaintenanceResult, error)
	HasEndOfDayArchive(context.Context, string) (bool, error)
	HasStockKlineArchive(context.Context, string) (bool, error)
	FinalizeArchive(context.Context, string) error
	CollectStockBoardRelations(context.Context, string) error
	HasStockBoardRelations(context.Context, string) (bool, error)
}

type archivePartCollector interface {
	CollectEndOfDayPart(context.Context, time.Time, graymarket.RankType) error
	HasEndOfDayPart(context.Context, string, graymarket.RankType) (bool, error)
}

type endOfDayProgressCollector interface {
	RecoverEndOfDayProgress(context.Context, time.Time) error
}

type fundingSealer interface {
	SealEndOfDayFunding(context.Context, string) error
}

type weeklyKlineCollector interface {
	CollectWeeklyStockKlineRange(context.Context, time.Time, time.Time) (int, []string, error)
}

type limitUpCollector interface {
	CollectLimitUpEvents(context.Context, time.Time) error
	HasLimitUpArchive(context.Context, string) (bool, error)
}

type thsFocusCollector interface {
	CollectThsFocus(context.Context, time.Time) error
	HasThsFocusArchive(context.Context, string) (bool, error)
}

type proxyPrewarmer interface {
	PrepareUpstream(context.Context, string) error
}

type Options struct {
	SuccessRunRetentionDays int
	FailureRunRetentionDays int
	Jobs                    JobStore
	InstanceID              string
	// DisabledKinds suppresses individual job kinds (minute, relations,
	// end-of-day-industry, end-of-day-concept, end-of-day-stock,
	// stock-kline, maintenance, cleanup, startup-recovery). Disabled kinds
	// are neither enqueued nor claimed, so a lane whose upstream is blocked
	// cannot interfere with the remaining collection lanes.
	DisabledKinds         map[string]struct{}
	ProxyPrewarmEnabled   bool
	LimitUpArchiveEnabled bool
	THSAccountDataEnabled bool
	BarkURL               string
}

type Scheduler struct {
	collector      collectorService
	calendar       *tradingcalendar.Calendar
	logger         *slog.Logger
	location       *time.Location
	jobs           JobStore
	owner          string
	mu             sync.Mutex
	running        map[string]bool
	lastKeys       map[string]struct{}
	lastLeaseSweep time.Time
	jobsWG         sync.WaitGroup
	options        Options
	jobClock       func() time.Time
}

func New(service collectorService, calendar *tradingcalendar.Calendar, logger *slog.Logger, options ...Options) (*Scheduler, error) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return nil, err
	}
	config := Options{SuccessRunRetentionDays: 30, FailureRunRetentionDays: 180, Jobs: noopJobStore{}}
	if len(options) > 0 {
		provided := options[0]
		if provided.SuccessRunRetentionDays > 0 {
			config.SuccessRunRetentionDays = provided.SuccessRunRetentionDays
		}
		if provided.FailureRunRetentionDays > 0 {
			config.FailureRunRetentionDays = provided.FailureRunRetentionDays
		}
		if provided.Jobs != nil {
			config.Jobs = provided.Jobs
		}
		config.InstanceID = provided.InstanceID
		if len(provided.DisabledKinds) > 0 {
			config.DisabledKinds = provided.DisabledKinds
		}
		config.ProxyPrewarmEnabled = provided.ProxyPrewarmEnabled
		config.LimitUpArchiveEnabled = provided.LimitUpArchiveEnabled
		config.THSAccountDataEnabled = provided.THSAccountDataEnabled
		config.BarkURL = strings.TrimSpace(provided.BarkURL)
	}
	owner := strings.TrimSpace(config.InstanceID)
	if owner == "" {
		var seed [8]byte
		if _, err := rand.Read(seed[:]); err != nil {
			return nil, fmt.Errorf("generate scheduler owner: %w", err)
		}
		owner = hex.EncodeToString(seed[:])
	}
	return &Scheduler{
		collector: service,
		calendar:  calendar,
		logger:    logger,
		location:  location,
		jobs:      config.Jobs,
		owner:     owner,
		running:   make(map[string]bool),
		lastKeys:  make(map[string]struct{}),
		options:   config,
		jobClock:  time.Now,
	}, nil
}

func (s *Scheduler) Run(ctx context.Context) {
	current := time.Now().In(s.location)
	s.recoverLatestArchive(ctx, current)
	s.recoverLatestEvents(ctx, current)
	s.enqueueReplayableJobs(ctx, current)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// Wait for in-flight job goroutines so they can persist their final
			// job status before the caller closes the store. Their contexts are
			// already cancelled, so this returns promptly.
			s.jobsWG.Wait()
			return
		case now := <-ticker.C:
			current := now.In(s.location)
			s.expireLeases(ctx, current)
			s.startDueJobs(ctx, current)
			s.check(ctx, current)
		}
	}
}

func (s *Scheduler) expireLeases(ctx context.Context, now time.Time) {
	// Lease expiry is a coarse recovery mechanism (leases run minutes long);
	// sweeping every tick issued two write statements per second on the
	// single writer connection, competing with in-flight collection
	// transactions all day. Only Run's goroutine touches lastLeaseSweep.
	if now.Sub(s.lastLeaseSweep) < 30*time.Second {
		return
	}
	s.lastLeaseSweep = now
	if err := s.jobs.ExpireLeasedJobs(ctx, now); err != nil {
		s.logger.Error("expire scheduler leases", "error", err)
	}
}

func (s *Scheduler) startDueJobs(ctx context.Context, now time.Time) {
	due, err := s.jobs.DueScheduledJobs(ctx, now, 16)
	if err != nil {
		s.logger.Error("query due scheduled jobs", "error", err)
		return
	}
	for _, job := range due {
		s.claimAndLaunch(ctx, job, now)
	}
}

func (s *Scheduler) enqueueReplayableJobs(ctx context.Context, now time.Time) {
	tradeDate := now.Format("2006-01-02")
	// Relations are actual daily observations, including non-trading days.
	// The single durable job can resume a failed morning at lunch or at night.
	relationAt := parseShanghaiTime(tradeDate, "07:00", now)
	if s.kindEnabled("relations") && !relationAt.After(now) {
		if err := s.jobs.EnsureScheduledJob(ctx, newScheduledJob("relations", relationAt, tradeDate)); err != nil {
			s.logger.Error("enqueue daily relations", "trade_date", tradeDate, "error", err)
		}
	}
	prewarmAt := parseShanghaiTime(tradeDate, "06:55", now)
	if s.kindEnabled("proxy-prewarm-relations") && !prewarmAt.After(now) {
		job := newScheduledJob("proxy-prewarm-relations", prewarmAt, tradeDate)
		if !s.isPrewarmExpired(job, now) {
			if err := s.jobs.EnsureScheduledJob(ctx, job); err != nil {
				s.logger.Error("enqueue relation prewarm", "trade_date", tradeDate, "error", err)
			}
		}
	}
	if !s.calendar.IsTradingDay(now) {
		return
	}
	weeklyKlineDay := s.isWeeklyKlineDay(now)
	plans := []struct {
		kind string
		at   string
	}{
		{"cleanup", "09:00"}, {"maintenance", "09:05"},
		{"end-of-day-industry", "16:30"}, {"end-of-day-industry", "16:35"}, {"end-of-day-industry", "16:40"},
		{"end-of-day-concept", "16:30"}, {"end-of-day-concept", "16:35"}, {"end-of-day-concept", "16:40"},
		{"end-of-day-stock", "16:30"}, {"end-of-day-stock", "16:35"}, {"end-of-day-stock", "16:40"},
		{"end-of-day-events", "16:30"}, {"end-of-day-events", "16:35"}, {"end-of-day-events", "16:40"},
		{"ths-focus", "16:45"},
		{"ths-account-data", "16:50"}, {"ths-account-data", "17:10"}, {"ths-account-data", "17:50"},
	}
	if weeklyKlineDay {
		plans = append(plans, struct {
			kind string
			at   string
		}{"weekly-kline", "18:00"})
	}
	plans = append(plans, struct {
		kind string
		at   string
	}{"storage-archive", "20:30"})
	for _, plan := range plans {
		if !s.kindEnabled(plan.kind) {
			continue
		}
		plannedAt, err := time.ParseInLocation("2006-01-02 15:04", tradeDate+" "+plan.at, s.location)
		if err != nil || plannedAt.After(now) {
			continue
		}
		// Later retry invitations are redundant when an earlier instance is still queued.
		job := newScheduledJob(plan.kind, plannedAt, tradeDate)
		if err := s.jobs.EnsureScheduledJob(ctx, job); err != nil {
			s.logger.Error("enqueue replayable scheduled job", "kind", plan.kind, "trade_date", tradeDate, "error", err)
		}
	}
	if s.options.ProxyPrewarmEnabled {
		prewarmPlans := []struct {
			kind  string
			clock string
		}{
			{"proxy-prewarm-boards", "09:26"},
			{"proxy-prewarm-boards", "12:56"},
			{"proxy-prewarm-end-of-day", "16:25"},
		}
		if weeklyKlineDay {
			prewarmPlans = append(prewarmPlans, struct {
				kind  string
				clock string
			}{"proxy-prewarm-stock-kline", "17:55"})
		}
		for _, prewarmPlan := range prewarmPlans {
			if !s.kindEnabled(prewarmPlan.kind) {
				continue
			}
			plannedAt, parseErr := time.ParseInLocation("2006-01-02 15:04", tradeDate+" "+prewarmPlan.clock, s.location)
			if parseErr != nil || plannedAt.After(now) {
				continue
			}
			prewarmJob := newScheduledJob(prewarmPlan.kind, plannedAt, tradeDate)
			if s.isPrewarmExpired(prewarmJob, now) {
				continue
			}
			if ensureErr := s.jobs.EnsureScheduledJob(ctx, prewarmJob); ensureErr != nil {
				s.logger.Error("enqueue replayable prewarm job", "kind", prewarmPlan.kind, "trade_date", tradeDate, "error", ensureErr)
			}
		}
	}
}

func newScheduledJob(kind string, plannedAt time.Time, tradeDate string) ScheduledJob {
	policy := policyFor(kind)
	return ScheduledJob{
		JobKey: jobKey(plannedAt, kind, tradeDate), Kind: kind, TradeDate: tradeDate,
		PlannedAt: plannedAt, Status: JobQueued, MaxAttempts: policy.maxAttempts,
	}
}

func (s *Scheduler) check(ctx context.Context, current time.Time) {
	if current.Second() < 5 {
		return
	}
	s.startEvents(ctx, current)
	s.startThsFocus(ctx, current)
	s.startThsAccountData(ctx, current)
	s.startStorageArchive(ctx, current)
	s.checkPrewarm(ctx, current)
	kind := s.jobKind(current)
	if kind == "ths-focus" || kind == "ths-account-data" || kind == "storage-archive" {
		return
	}
	if kind == "" || kind != "cleanup" && kind != "maintenance" && kind != "relations" && !s.calendar.IsTradingDay(current) {
		return
	}
	if !s.kindEnabled(kind) {
		return
	}
	if kind == "end-of-day" {
		if _, ok := s.collector.(archivePartCollector); ok {
			for _, partKind := range []string{"end-of-day-industry", "end-of-day-concept", "end-of-day-stock"} {
				if !s.kindEnabled(partKind) {
					continue
				}
				s.startJob(ctx, partKind, current, current.Format("2006-01-02"))
			}
			return
		}
	}
	s.startJob(ctx, kind, current, current.Format("2006-01-02"))
}

func (s *Scheduler) startEvents(ctx context.Context, current time.Time) {
	if current.Hour() != 16 || current.Minute() != 30 && current.Minute() != 35 && current.Minute() != 40 {
		return
	}
	if !s.calendar.IsTradingDay(current) || !s.kindEnabled("end-of-day-events") {
		return
	}
	s.startJob(ctx, "end-of-day-events", current, current.Format("2006-01-02"))
}

// startStorageArchive runs verified hot-to-cold archival after the post-close
// collection window. The Python archiver owns copy/verify/commit/delete.
func (s *Scheduler) startStorageArchive(ctx context.Context, current time.Time) {
	if current.Hour() != 20 || current.Minute() != 30 || !s.calendar.IsTradingDay(current) || !s.kindEnabled("storage-archive") {
		return
	}
	s.startJob(ctx, "storage-archive", current, current.Format("2006-01-02"))
}

// startThsFocus enqueues the standalone THS focus supplement after the
// end-of-day event lane and before the stock-kline lane.
func (s *Scheduler) startThsFocus(ctx context.Context, current time.Time) {
	if current.Hour() != 16 || current.Minute() != 45 {
		return
	}
	if !s.calendar.IsTradingDay(current) || !s.kindEnabled("ths-focus") {
		return
	}
	s.startJob(ctx, "ths-focus", current, current.Format("2006-01-02"))
}

// startThsAccountData enqueues the restricted THS dataset job after the
// end-of-day-events lane has produced the day's limit-up archive.
func (s *Scheduler) startThsAccountData(ctx context.Context, current time.Time) {
	if !(current.Hour() == 16 && current.Minute() == 50 ||
		current.Hour() == 17 && (current.Minute() == 10 || current.Minute() == 50)) {
		return
	}
	if !s.calendar.IsTradingDay(current) || !s.kindEnabled("ths-account-data") {
		return
	}
	s.startJob(ctx, "ths-account-data", current, current.Format("2006-01-02"))
}

// thsAccountDataAvailable reports whether the wired collector can fetch the
// restricted THS dataset (it requires an authenticated account source).
func (s *Scheduler) thsAccountDataAvailable() bool {
	_, ok := s.collector.(thsAccountCollector)
	return ok
}

func (s *Scheduler) thsFocusAvailable() bool {
	_, ok := s.collector.(thsFocusCollector)
	return ok
}

func (scheduler *Scheduler) checkPrewarm(ctx context.Context, current time.Time) {
	if !scheduler.options.ProxyPrewarmEnabled {
		return
	}
	prewarmKind := prewarmJobKind(current)
	if prewarmKind != "proxy-prewarm-relations" && !scheduler.calendar.IsTradingDay(current) {
		return
	}
	if prewarmKind == "proxy-prewarm-stock-kline" && !scheduler.isWeeklyKlineDay(current) {
		return
	}
	if prewarmKind == "" || !scheduler.kindEnabled(prewarmKind) {
		return
	}
	scheduler.startJob(ctx, prewarmKind, current, current.Format("2006-01-02"))
}

type thsAccountCollector interface {
	CollectThsAccountData(ctx context.Context, runAt time.Time) error
}

type storageArchiver interface {
	ArchiveCompletedIntraday(context.Context, time.Time) error
}

func (s *Scheduler) kindEnabled(kind string) bool {
	if _, disabled := s.options.DisabledKinds[kind]; disabled {
		return false
	}
	if kind == "end-of-day-industry" || kind == "end-of-day-concept" || kind == "end-of-day-stock" {
		if _, disabled := s.options.DisabledKinds["end-of-day"]; disabled {
			return false
		}
	}
	if kind == "end-of-day-events" || kind == "ths-focus" || kind == "ths-account-data" {
		if !s.options.LimitUpArchiveEnabled {
			return false
		}
		if _, disabled := s.options.DisabledKinds["end-of-day"]; disabled {
			return false
		}
		if kind == "ths-account-data" {
			return s.options.THSAccountDataEnabled && s.thsAccountDataAvailable()
		}
		if kind == "ths-focus" {
			return s.thsFocusAvailable()
		}
	}
	if strings.HasPrefix(kind, "proxy-prewarm-") {
		if !s.options.ProxyPrewarmEnabled {
			return false
		}
		switch kind {
		case "proxy-prewarm-relations":
			return s.kindEnabled("relations")
		case "proxy-prewarm-boards":
			return s.kindEnabled("minute")
		case "proxy-prewarm-stock-kline":
			return s.kindEnabled("weekly-kline")
		case "proxy-prewarm-end-of-day":
			if _, disabled := s.options.DisabledKinds["end-of-day"]; disabled {
				return false
			}
			allPartsDisabled := !s.kindEnabled("end-of-day-industry") &&
				!s.kindEnabled("end-of-day-concept") &&
				!s.kindEnabled("end-of-day-stock")
			if allPartsDisabled {
				return false
			}
			return true
		default:
			return true
		}
	}
	// Historic per-day kline jobs may still exist in the durable queue.
	// Prices now run only through the independent weekly-kline job.
	if kind == "stock-kline" {
		return false
	}
	return true
}

func endOfDayPartKind(rankType graymarket.RankType) string {
	switch rankType {
	case graymarket.RankIndustry:
		return "end-of-day-industry"
	case graymarket.RankConcept:
		return "end-of-day-concept"
	default:
		return "end-of-day-stock"
	}
}

func (s *Scheduler) startJob(ctx context.Context, kind string, current time.Time, tradeDate string) bool {
	if !s.kindEnabled(kind) {
		return false
	}
	lane := jobLane(kind)
	key := jobKey(current, kind, tradeDate)

	// The in-memory dedupe comes first: while a job runs, every tick would
	// otherwise re-issue the (idempotent, but still write-locking) insert.
	s.mu.Lock()
	if _, seen := s.lastKeys[key]; seen {
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()

	// Persist the job before contending for the lane. Jobs that share a lane
	// (e.g. the industry/concept/stock end-of-day parts) would otherwise be
	// dropped without a trace when the lane is busy; by enqueuing first, a
	// rejected job stays queued in the store and startDueJobs picks it up once
	// the lane frees. EnsureScheduledJob is idempotent (INSERT ... DO NOTHING).
	job := newScheduledJob(kind, current.Truncate(time.Minute), tradeDate)
	if err := s.jobs.EnsureScheduledJob(ctx, job); err != nil {
		s.logger.Error("ensure scheduled job", "kind", kind, "job_key", key, "error", err)
		return false
	}

	s.mu.Lock()
	if s.running[lane] {
		s.mu.Unlock()
		return false
	}
	if _, seen := s.lastKeys[key]; seen {
		s.mu.Unlock()
		return false
	}
	s.lastKeys[key] = struct{}{}
	s.running[lane] = true
	s.mu.Unlock()

	leaseUntil := current.Add(policyFor(kind).timeout + 30*time.Second)
	claimed, ok, err := s.jobs.ClaimScheduledJob(ctx, job, s.owner, current, leaseUntil)
	if err != nil {
		s.release(lane, key, current)
		s.logger.Error("claim scheduled job", "kind", kind, "job_key", key, "error", err)
		return false
	}
	if !ok {
		s.release(lane, key, current)
		return false
	}
	s.jobsWG.Add(1)
	go func() {
		defer s.jobsWG.Done()
		defer s.release(lane, key, current)
		s.runJob(ctx, claimed, current)
	}()
	return true
}

func (s *Scheduler) claimAndLaunch(ctx context.Context, candidate ScheduledJob, now time.Time) bool {
	if !s.kindEnabled(candidate.Kind) {
		return false
	}
	lane := jobLane(candidate.Kind)
	key := candidate.JobKey
	s.mu.Lock()
	if s.running[lane] {
		if _, seen := s.lastKeys[key]; seen {
			s.mu.Unlock()
			return false
		}
		s.mu.Unlock()
		return false
	}
	if _, seen := s.lastKeys[key]; seen {
		s.mu.Unlock()
		return false
	}
	s.lastKeys[key] = struct{}{}
	s.running[lane] = true
	s.mu.Unlock()
	leaseUntil := now.Add(policyFor(candidate.Kind).timeout + 30*time.Second)
	claimed, ok, err := s.jobs.ClaimScheduledJob(ctx, candidate, s.owner, now, leaseUntil)
	if err != nil {
		s.release(lane, key, now)
		s.logger.Error("claim due scheduled job", "kind", candidate.Kind, "job_key", key, "error", err)
		return false
	}
	if !ok {
		s.release(lane, key, now)
		return false
	}
	s.jobsWG.Add(1)
	go func() {
		defer s.jobsWG.Done()
		defer s.release(lane, key, now)
		s.runJob(ctx, claimed, now)
	}()
	return true
}

func (s *Scheduler) release(lane, key string, current time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lastKeys, key)
	s.running[lane] = false
	s.pruneLocked(current)
}

func (s *Scheduler) runJob(parent context.Context, job ScheduledJob, current time.Time) {
	startedAt := s.jobClock().UTC()
	// A delayed claim must use the actual market window, not an old tick.
	deadline, err := s.executionDeadline(job, startedAt)
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()

	if err == nil {
		if job.Kind == "relations" {
			s.logger.Info("scheduled relation sync starting", "trade_date", job.TradeDate,
				"planned_at", job.PlannedAt, "started_at", startedAt, "deadline", deadline, "attempt", job.AttemptCount)
		}
		executionAt := current
		if job.Kind == "relations" || job.Kind == "proxy-prewarm-relations" {
			executionAt = startedAt.In(s.location)
		}
		err = s.executeJob(ctx, job, executionAt)
	}
	finishedAt := s.jobClock().UTC()
	job.DurationMS = finishedAt.Sub(startedAt).Milliseconds()
	switch {
	case errors.Is(err, errRelationDateClosed), errors.Is(err, errLegacyRelationJob):
		job.Status = JobSkipped
		job.LastErrorCode, job.LastError = "obsolete_relation_job", err.Error()
		job.RetryAt = nil
	case errors.Is(err, errRelationWindowClosed):
		job.Status = JobFailed
		job.LastErrorCode, job.LastError = "outside_relation_window", err.Error()
	case errors.Is(err, errPrewarmWindowClosed):
		job.Status = JobSkipped
		job.LastErrorCode, job.LastError = "outside_prewarm_window", err.Error()
		job.RetryAt = nil
	case ctx.Err() != nil && parent.Err() == nil:
		job.Status = JobFailed
		job.LastErrorCode, job.LastError = "timeout", ctx.Err().Error()
	case err == nil:
		job.Status = JobSucceeded
	default:
		job.Status = JobFailed
		job.LastErrorCode, job.LastError = errorCode(err), err.Error()
	}
	if job.Status == JobFailed {
		policy := policyFor(job.Kind)
		retryAt := finishedAt.Add(policy.retryAfter)
		if job.AttemptCount >= policy.maxAttempts {
			job.RetryAt = nil
		} else if job.Kind == "relations" {
			if errors.Is(err, errRelationWindowClosed) {
				retryAt = finishedAt
			}
			job.RetryAt = s.nextRelationRetry(job.TradeDate, retryAt)
		} else {
			_, retryErr := s.executionDeadline(job, retryAt)
			if retryErr == nil {
				job.RetryAt = &retryAt
			} else {
				job.RetryAt = nil
			}
		}
	}
	if err := s.jobs.FinishScheduledJob(context.WithoutCancel(ctx), job); err != nil {
		s.logger.Error("finish scheduled job", "kind", job.Kind, "job_key", job.JobKey, "error", err)
	}
	if job.Status == JobFailed && job.AttemptCount >= policyFor(job.Kind).maxAttempts {
		s.notifyBark(context.WithoutCancel(ctx), job)
	}
	if job.Status == JobSkipped {
		s.logger.Warn("scheduled job skipped", "kind", job.Kind, "trade_date", job.TradeDate,
			"planned_at", job.PlannedAt, "started_at", startedAt, "reason", err)
	} else if err != nil {
		s.logger.Error("scheduled job failed", "kind", job.Kind, "trade_date", job.TradeDate,
			"at", current, "attempt", job.AttemptCount, "retry_at", job.RetryAt, "error", err)
	}
}

func (s *Scheduler) notifyBark(ctx context.Context, job ScheduledJob) {
	if s.options.BarkURL == "" {
		return
	}
	body := fmt.Sprintf("ShadowFlow 任务最终失败\n任务: %s\n交易日: %s\n尝试: %d/%d\n错误: %s",
		job.Kind, job.TradeDate, job.AttemptCount, policyFor(job.Kind).maxAttempts, job.LastError)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.options.BarkURL,
		strings.NewReader(body))
	if err != nil {
		s.logger.Error("build Bark notification", "kind", job.Kind, "error", err)
		return
	}
	request.Header.Set("Content-Type", "text/plain; charset=utf-8")
	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		s.logger.Error("send Bark notification", "kind", job.Kind, "error", err)
		return
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		s.logger.Error("Bark notification rejected", "kind", job.Kind, "status", response.StatusCode)
	}
}

func (s *Scheduler) executionDeadline(job ScheduledJob, startedAt time.Time) (time.Time, error) {
	deadline := startedAt.Add(policyFor(job.Kind).timeout)
	if strings.HasPrefix(job.Kind, "proxy-prewarm-") && s.isPrewarmExpired(job, startedAt) {
		return deadline, errPrewarmWindowClosed
	}
	if job.Kind == "relations" || job.Kind == "proxy-prewarm-relations" {
		if job.Kind == "relations" && job.JobKey != "" && job.JobKey != relationDailyJobKey(job.TradeDate) {
			return deadline, errLegacyRelationJob
		}
		cutoff, err := s.relationWindowEnd(job.TradeDate, startedAt)
		if err != nil {
			return deadline, err
		}
		if cutoff.Before(deadline) {
			deadline = cutoff
		}
		return deadline, nil
	}
	return deadline, nil
}

func (s *Scheduler) executeJob(ctx context.Context, job ScheduledJob, current time.Time) error {
	tradeDate := job.TradeDate
	switch job.Kind {
	case "minute":
		// Scheduled timestamps are persisted in UTC. Collection timestamps are
		// part of the Shanghai trading-day contract, so restore that location
		// before deriving the requested date and minute.
		return s.collector.CollectBoards(ctx, job.PlannedAt.In(s.location))
	case "end-of-day":
		if sealer, ok := s.collector.(fundingSealer); ok {
			return sealer.SealEndOfDayFunding(ctx, tradeDate)
		}
		if part, ok := s.collector.(archivePartCollector); ok {
			for _, rankType := range []graymarket.RankType{graymarket.RankIndustry, graymarket.RankConcept, graymarket.RankStock} {
				if !s.kindEnabled(endOfDayPartKind(rankType)) {
					continue
				}
				exists, partErr := part.HasEndOfDayPart(ctx, tradeDate, rankType)
				if partErr != nil {
					return partErr
				}
				if !exists {
					if partErr = part.CollectEndOfDayPart(ctx, parseShanghaiTime(tradeDate, "16:30", current), rankType); partErr != nil {
						return partErr
					}
				}
			}
			return nil
		}
		exists, err := s.collector.HasEndOfDayArchive(ctx, tradeDate)
		if err != nil {
			return err
		}
		if exists {
			s.logger.Info("end-of-day archive already available; skipping retry", "trade_date", tradeDate, "at", current)
			return nil
		}
		return s.collector.CollectEndOfDay(ctx, parseShanghaiTime(tradeDate, "16:30", current))
	case "end-of-day-industry", "end-of-day-concept", "end-of-day-stock":
		part, ok := s.collector.(archivePartCollector)
		if !ok {
			return fmt.Errorf("archive part collector is unavailable")
		}
		rankType := graymarket.RankStock
		if job.Kind == "end-of-day-industry" {
			rankType = graymarket.RankIndustry
		}
		if job.Kind == "end-of-day-concept" {
			rankType = graymarket.RankConcept
		}
		exists, err := part.HasEndOfDayPart(ctx, tradeDate, rankType)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
		return part.CollectEndOfDayPart(ctx, parseShanghaiTime(tradeDate, "16:30", current), rankType)
	case "end-of-day-events":
		events, ok := s.collector.(limitUpCollector)
		if !ok {
			return fmt.Errorf("limit-up event collector is unavailable")
		}
		exists, err := events.HasLimitUpArchive(ctx, tradeDate)
		if err != nil {
			return err
		}
		runAt := parseShanghaiTime(tradeDate, "16:30", current)
		var eventErr error
		if !exists {
			eventErr = events.CollectLimitUpEvents(ctx, runAt)
		}
		return eventErr
	case "ths-focus":
		supplementary, ok := s.collector.(thsFocusCollector)
		if !ok {
			return fmt.Errorf("THS focus collector is unavailable")
		}
		complete, err := supplementary.HasThsFocusArchive(ctx, tradeDate)
		if err != nil {
			return err
		}
		if complete {
			return nil
		}
		return supplementary.CollectThsFocus(ctx, parseShanghaiTime(tradeDate, "16:45", current))
	case "ths-account-data":
		account, ok := s.collector.(thsAccountCollector)
		if !ok {
			return fmt.Errorf("THS account data collector is unavailable")
		}
		return account.CollectThsAccountData(ctx, parseShanghaiTime(tradeDate, "16:50", current))
	case "cleanup":
		return s.collector.CleanupArchivedIntraday(ctx, tradeDate)
	case "storage-archive":
		archive, ok := s.collector.(storageArchiver)
		if !ok {
			return nil
		}
		return archive.ArchiveCompletedIntraday(ctx, current)
	case "maintenance":
		_, err := s.collector.Maintain(ctx, current, s.options.SuccessRunRetentionDays, s.options.FailureRunRetentionDays)
		return err
	case "stock-kline":
		exists, err := s.collector.HasStockKlineArchive(ctx, tradeDate)
		if err != nil {
			return err
		}
		if exists {
			return s.collector.FinalizeArchive(ctx, tradeDate)
		}
		endExists, err := s.collector.HasEndOfDayArchive(ctx, tradeDate)
		if err != nil {
			return err
		}
		if !endExists {
			s.logger.Warn("stock kline archive is waiting for end-of-day money archive", "trade_date", tradeDate, "at", current)
			return fmt.Errorf("%w: end-of-day archive for %s", errDependencyUnavailable, tradeDate)
		}
		return s.collector.CollectStockKlines(ctx, parseShanghaiTime(tradeDate, "16:15", current))
	case "weekly-kline":
		klineRange, ok := s.collector.(weeklyKlineCollector)
		if !ok {
			return fmt.Errorf("weekly kline collector is unavailable")
		}
		to, err := time.ParseInLocation("2006-01-02", tradeDate, s.location)
		if err != nil {
			return err
		}
		failedStocks, incompleteDates, err := klineRange.CollectWeeklyStockKlineRange(ctx, previousMonday(to), weeklyKlineEnd(to))
		if err != nil {
			return err
		}
		if failedStocks > 0 || len(incompleteDates) > 0 {
			return fmt.Errorf("weekly kline archive incomplete: failed_stocks=%d incomplete_dates=%v",
				failedStocks, incompleteDates)
		}
		return nil
	case "relations":
		if _, err := s.executionDeadline(job, current); err != nil {
			return err
		}
		exists, err := s.collector.HasStockBoardRelations(ctx, tradeDate)
		if err != nil {
			return err
		}
		if exists {
			s.logger.Info("stock-board relations already synchronized; skipping retry", "trade_date", tradeDate, "at", current)
			return nil
		}
		return s.collector.CollectStockBoardRelations(ctx, tradeDate)
	case "proxy-prewarm-relations", "proxy-prewarm-boards", "proxy-prewarm-end-of-day", "proxy-prewarm-stock-kline":
		completed, checkErr := s.isPrewarmTargetCompleted(ctx, job.Kind, tradeDate, current)
		if checkErr != nil {
			return checkErr
		}
		if completed {
			return nil
		}
		purpose, found := prewarmPurpose(job.Kind)
		if !found {
			return fmt.Errorf("unknown prewarm job kind %q", job.Kind)
		}
		prewarmer, okService := s.collector.(proxyPrewarmer)
		if !okService {
			return fmt.Errorf("proxy prewarmer is unavailable")
		}
		return prewarmer.PrepareUpstream(ctx, purpose)
	case "startup-recovery":
		return s.recoverArchive(ctx, tradeDate, current)
	default:
		return fmt.Errorf("unknown scheduled job kind %q", job.Kind)
	}
}

func (s *Scheduler) recoverLatestArchive(ctx context.Context, current time.Time) {
	if !s.kindEnabled("startup-recovery") {
		return
	}
	tradeDate, ok := recoveryTradeDate(s.calendar, current)
	if !ok {
		return
	}
	s.startJob(ctx, "startup-recovery", current, tradeDate)
}

func (s *Scheduler) recoverLatestEvents(ctx context.Context, current time.Time) {
	if !s.kindEnabled("end-of-day-events") {
		return
	}
	tradeDate, ok := recoveryTradeDate(s.calendar, current)
	if !ok {
		return
	}
	s.startJob(ctx, "end-of-day-events", current, tradeDate)
}

func (s *Scheduler) recoverArchive(ctx context.Context, tradeDate string, current time.Time) error {
	var combined error
	allPartsEnabled := s.kindEnabled("end-of-day") &&
		s.kindEnabled("end-of-day-industry") &&
		s.kindEnabled("end-of-day-concept") &&
		s.kindEnabled("end-of-day-stock")
	if s.kindEnabled("end-of-day") {
		if progress, ok := s.collector.(endOfDayProgressCollector); ok && allPartsEnabled {
			if err := progress.RecoverEndOfDayProgress(ctx, parseShanghaiTime(tradeDate, "16:30", current)); err != nil {
				combined = errors.Join(combined, fmt.Errorf("recover funding archive: %w", err))
			}
		} else if part, ok := s.collector.(archivePartCollector); ok {
			for _, rankType := range []graymarket.RankType{graymarket.RankIndustry, graymarket.RankConcept, graymarket.RankStock} {
				if !s.kindEnabled(endOfDayPartKind(rankType)) {
					continue
				}
				exists, err := part.HasEndOfDayPart(ctx, tradeDate, rankType)
				if err != nil {
					combined = errors.Join(combined, fmt.Errorf("check %s archive: %w", rankType, err))
					continue
				}
				if exists {
					s.logger.Info("startup archive part already available; skipping", "trade_date", tradeDate, "rank_type", rankType)
					continue
				}
				if err := part.CollectEndOfDayPart(ctx, parseShanghaiTime(tradeDate, "16:30", current), rankType); err != nil {
					// The other archive parts are independently retryable.
					combined = errors.Join(combined, fmt.Errorf("recover %s archive: %w", rankType, err))
				}
			}
		} else {
			exists, err := s.collector.HasEndOfDayArchive(ctx, tradeDate)
			if err != nil {
				combined = errors.Join(combined, err)
			}
			if err == nil && !exists {
				if err := s.collector.CollectEndOfDay(ctx, parseShanghaiTime(tradeDate, "16:30", current)); err != nil {
					combined = errors.Join(combined, err)
				}
			}
		}
	}
	if combined != nil {
		return combined
	}
	if allPartsEnabled {
		if err := s.collector.FinalizeArchive(ctx, tradeDate); err != nil {
			return err
		}
	} else {
		endExists, err := s.collector.HasEndOfDayArchive(ctx, tradeDate)
		if err != nil {
			return err
		}
		if endExists {
			if err := s.collector.FinalizeArchive(ctx, tradeDate); err != nil {
				return err
			}
		}
	}
	if !s.kindEnabled("cleanup") {
		return nil
	}
	return s.collector.CleanupArchivedIntraday(ctx, current.Format("2006-01-02"))
}

func recoveryTradeDate(calendar *tradingcalendar.Calendar, current time.Time) (string, bool) {
	if calendar.IsTradingDay(current) {
		afterOpen := current.Hour() > 9 || current.Hour() == 9 && current.Minute() >= 30
		if afterOpen && current.Hour() < 16 {
			return "", false
		}
	}
	var day time.Time
	if calendar.IsTradingDay(current) && current.Hour() >= 16 {
		day = current
	} else {
		day = calendar.PreviousTradingDay(current)
	}
	return day.Format("2006-01-02"), true
}

func parseShanghaiTime(tradeDate, clock string, fallback time.Time) time.Time {
	location := fallback.Location()
	value, err := time.ParseInLocation("2006-01-02 15:04", tradeDate+" "+clock, location)
	if err != nil {
		return time.Date(fallback.Year(), fallback.Month(), fallback.Day(), 16, 0, 0, 0, location)
	}
	return value
}

func previousMonday(day time.Time) time.Time {
	offset := (int(day.Weekday()) + 6) % 7
	return time.Date(day.Year(), day.Month(), day.Day()-offset, 0, 0, 0, 0, day.Location())
}

func weeklyKlineEnd(day time.Time) time.Time {
	switch day.Weekday() {
	case time.Saturday:
		return day.AddDate(0, 0, -1)
	case time.Sunday:
		return day.AddDate(0, 0, -2)
	default:
		return day
	}
}

func jobLane(kind string) string {
	if strings.HasPrefix(kind, "proxy-prewarm-") {
		return "proxy-prewarm"
	}
	switch kind {
	case "minute":
		return "intraday"
	case "relations":
		return "relations"
	case "maintenance":
		return "maintenance"
	case "storage-archive":
		return "maintenance"
	case "end-of-day-industry", "end-of-day-concept", "end-of-day-stock":
		return "archive"
	case "end-of-day-events":
		return "event-archive"
	default:
		return "archive"
	}
}

func (s *Scheduler) isWeeklyKlineDay(day time.Time) bool {
	if s == nil || s.calendar == nil {
		return day.Weekday() == time.Friday
	}
	if !s.calendar.IsTradingDay(day) {
		return false
	}
	for next := day.AddDate(0, 0, 1); next.Weekday() != time.Monday; next = next.AddDate(0, 0, 1) {
		if s.calendar.IsTradingDay(next) {
			return false
		}
	}
	return true
}

func jobKind(current time.Time) string {
	return (*Scheduler)(nil).jobKind(current)
}

func (s *Scheduler) jobKind(current time.Time) string {
	switch {
	case isTradingMinute(current):
		return "minute"
	case current.Hour() == 16 && (current.Minute() == 30 || current.Minute() == 35 || current.Minute() == 40):
		return "end-of-day"
	case current.Hour() == 16 && current.Minute() == 45:
		return "ths-focus"
	case current.Hour() == 16 && current.Minute() == 50,
		current.Hour() == 17 && (current.Minute() == 10 || current.Minute() == 50):
		return "ths-account-data"
	case current.Hour() == 18 && current.Minute() == 0 && s.isWeeklyKlineDay(current):
		return "weekly-kline"
	case current.Hour() == 9 && current.Minute() == 0:
		return "cleanup"
	case current.Hour() == 9 && current.Minute() == 5:
		return "maintenance"
	case current.Hour() == 20 && current.Minute() == 30:
		return "storage-archive"
	case current.Hour() == 7 && current.Minute() == 0:
		return "relations"
	default:
		return ""
	}
}

func isTradingMinute(value time.Time) bool {
	timeOfDay := value.Format("15:04")
	return timeOfDay >= "09:31" && timeOfDay <= "11:30" || timeOfDay >= "13:01" && timeOfDay <= "15:00"
}

const prewarmExpiryWindow = 10 * time.Minute

func prewarmJobKind(current time.Time) string {
	currentHour, currentMinute := current.Hour(), current.Minute()
	switch {
	case currentHour == 6 && currentMinute == 55:
		return "proxy-prewarm-relations"
	case currentHour == 9 && currentMinute == 26,
		currentHour == 12 && currentMinute == 56:
		return "proxy-prewarm-boards"
	case currentHour == 16 && currentMinute == 25:
		return "proxy-prewarm-end-of-day"
	case currentHour == 17 && currentMinute == 55:
		return "proxy-prewarm-stock-kline"
	default:
		return ""
	}
}

func prewarmPurpose(kind string) (string, bool) {
	switch kind {
	case "proxy-prewarm-relations":
		return "relations", true
	case "proxy-prewarm-boards":
		return "boards", true
	case "proxy-prewarm-end-of-day":
		return "end-of-day", true
	case "proxy-prewarm-stock-kline":
		return "stock-kline", true
	default:
		return "", false
	}
}

func (scheduler *Scheduler) isPrewarmExpired(job ScheduledJob, targetTime time.Time) bool {
	plannedInLocation := job.PlannedAt.In(scheduler.location)
	targetInLocation := targetTime.In(scheduler.location)
	if plannedInLocation.Format("2006-01-02") != targetInLocation.Format("2006-01-02") {
		return true
	}
	if plannedInLocation.Hour() < 12 && targetInLocation.Hour() >= 12 {
		return true
	}
	if targetTime.Sub(job.PlannedAt) > prewarmExpiryWindow {
		return true
	}
	return false
}

func (scheduler *Scheduler) isPrewarmTargetCompleted(ctx context.Context, kind, tradeDate string, current time.Time) (bool, error) {
	switch kind {
	case "proxy-prewarm-relations":
		exists, queryErr := scheduler.collector.HasStockBoardRelations(ctx, tradeDate)
		if queryErr != nil {
			return false, queryErr
		}
		if exists {
			scheduler.logger.Info("stock-board relations already synchronized; skipping proxy prewarm", "trade_date", tradeDate, "at", current)
			return true, nil
		}
		return false, nil
	case "proxy-prewarm-stock-kline":
		exists, queryErr := scheduler.collector.HasStockKlineArchive(ctx, tradeDate)
		if queryErr != nil {
			return false, queryErr
		}
		if exists {
			scheduler.logger.Info("stock-kline archive already available; skipping proxy prewarm", "trade_date", tradeDate, "at", current)
			return true, nil
		}
		return false, nil
	case "proxy-prewarm-end-of-day":
		if partCollector, okCollector := scheduler.collector.(archivePartCollector); okCollector {
			hasAnyEnabled := false
			allEnabledExist := true
			for _, rankType := range []graymarket.RankType{graymarket.RankIndustry, graymarket.RankConcept, graymarket.RankStock} {
				if !scheduler.kindEnabled(endOfDayPartKind(rankType)) {
					continue
				}
				hasAnyEnabled = true
				exists, partErr := partCollector.HasEndOfDayPart(ctx, tradeDate, rankType)
				if partErr != nil {
					return false, partErr
				}
				if !exists {
					allEnabledExist = false
					break
				}
			}
			if hasAnyEnabled && allEnabledExist {
				scheduler.logger.Info("end-of-day archive already available; skipping proxy prewarm", "trade_date", tradeDate, "at", current)
				return true, nil
			}
			return false, nil
		}
		exists, queryErr := scheduler.collector.HasEndOfDayArchive(ctx, tradeDate)
		if queryErr != nil {
			return false, queryErr
		}
		if exists {
			scheduler.logger.Info("end-of-day archive already available; skipping proxy prewarm", "trade_date", tradeDate, "at", current)
			return true, nil
		}
		return false, nil
	default:
		return false, nil
	}
}

func jobKey(current time.Time, kind, tradeDate string) string {
	if kind == "relations" {
		return relationDailyJobKey(tradeDate)
	}
	return current.Format("2006-01-02T15:04") + ":" + kind + ":" + tradeDate
}

func errorCode(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errDependencyUnavailable):
		return "dependency_unavailable"
	default:
		return "job_failed"
	}
}

func (s *Scheduler) pruneLocked(current time.Time) {
	cutoff := current.Add(-24 * time.Hour).Format("2006-01-02")
	for key := range s.lastKeys {
		if len(key) >= 10 && key[:10] < cutoff {
			delete(s.lastKeys, key)
		}
	}
}
