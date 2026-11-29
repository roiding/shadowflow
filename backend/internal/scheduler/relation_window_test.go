package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

func TestRelationRetriesMoveToLunchAndEveningWithoutCrossingDate(t *testing.T) {
	location := time.FixedZone("Asia/Shanghai", 8*60*60)
	s := &Scheduler{location: location}
	for _, tc := range []struct{ after, want string }{
		{"09:20", "09:20"}, {"09:40", "11:30"}, {"11:40", "11:40"},
		{"12:59", "12:59"}, {"13:10", "15:00"}, {"15:30", "15:30"}, {"23:59", "23:59"},
	} {
		at, _ := time.ParseInLocation("2006-01-02 15:04", "2026-09-07 "+tc.after, location)
		retry := s.nextRelationRetry("2026-09-07", at)
		if retry == nil || retry.Format("15:04") != tc.want {
			t.Fatalf("%s: retry=%v want=%s", tc.after, retry, tc.want)
		}
	}
	nextDay := time.Date(2026, 9, 8, 0, 0, 0, 0, location)
	if retry := s.nextRelationRetry("2026-09-07", nextDay); retry != nil {
		t.Fatalf("old observation retried across midnight: %v", retry)
	}
}

func TestRelationWindowIsWholeDayOnExchangeHoliday(t *testing.T) {
	calendar, err := tradingcalendar.NewCalendar([]string{"2026-10-01"}, nil, "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(&schedulerCollector{}, calendar, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 1, 10, 30, 0, 0, s.location)
	end, err := s.relationWindowEnd("2026-10-01", at.UTC())
	if err != nil || end.In(s.location).Format("2006-01-02 15:04") != "2026-10-02 00:00" {
		t.Fatalf("holiday was incorrectly treated as an open market: end=%v err=%v", end, err)
	}
	jobs := &replayRecordingJobStore{}
	s.jobs = jobs
	s.enqueueReplayableJobs(context.Background(), at)
	if len(jobs.jobs) != 1 || jobs.jobs[0].Kind != "relations" {
		t.Fatalf("holiday should enqueue only the daily relations observation: %+v", jobs.jobs)
	}
}

func TestRelationSuccessStopsLaterAttempts(t *testing.T) {
	collector := &prewarmRecordingCollector{hasRelations: true}
	s, err := New(collector, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 9, 7, 20, 0, 0, 0, s.location)
	job := newScheduledJob("relations", at, "2026-09-07")
	if err := s.executeJob(context.Background(), job, at); err != nil || len(collector.calls) != 0 {
		t.Fatalf("successful observation was rescanned: calls=%v err=%v", collector.calls, err)
	}
	open := time.Date(2026, 9, 7, 10, 0, 0, 0, s.location)
	if err := s.executeJob(context.Background(), job, open); !errors.Is(err, errRelationWindowClosed) {
		t.Fatalf("open-market execution was accepted: %v", err)
	}
}

func TestFailedDailyRelationJobPersistsItsNextClosedWindow(t *testing.T) {
	for _, tc := range []struct{ started, finished, retry string }{
		{"09:20", "09:25", "11:30"}, {"12:55", "13:00", "15:00"},
		{"22:55", "23:00", "23:30"}, {"23:45", "23:55", ""},
		{"09:31", "09:31", "11:30"},
	} {
		t.Run(tc.started, func(t *testing.T) {
			jobs := &recordingJobStore{finished: make(chan ScheduledJob, 1)}
			collector := &prewarmRecordingCollector{relationsErr: errors.New("fixture upstream failure")}
			s, err := New(collector, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{Jobs: jobs})
			if err != nil {
				t.Fatal(err)
			}
			// The injected job clock also exercises actual-execution checks
			// when a previously valid tick is delayed into market hours.
			day := "2099-09-07"
			started, _ := time.ParseInLocation("2006-01-02 15:04", day+" "+tc.started, s.location)
			finished, _ := time.ParseInLocation("2006-01-02 15:04", day+" "+tc.finished, s.location)
			calls := 0
			s.jobClock = func() time.Time {
				calls++
				if calls == 1 {
					return started
				}
				return finished
			}
			job := newScheduledJob("relations", started, day)
			job.AttemptCount = 5
			s.runJob(context.Background(), job, started.Add(-time.Minute))
			saved := <-jobs.finished
			if saved.Status != JobFailed {
				t.Fatalf("failed daily job became terminal: %+v", saved)
			}
			if tc.retry == "" {
				if saved.RetryAt != nil {
					t.Fatalf("late retry crossed the date: %+v", saved)
				}
			} else if saved.RetryAt == nil || saved.RetryAt.In(s.location).Format("15:04") != tc.retry {
				t.Fatalf("wrong persisted retry: %+v want=%s", saved, tc.retry)
			}
		})
	}
}
