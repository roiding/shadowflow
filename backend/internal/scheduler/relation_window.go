package scheduler

import (
	"fmt"
	"time"
)

// A relation retry uses the same Shanghai observation date. On trading days
// it pauses at each regular-market opening; holidays/weekends are closed all
// day. A checkpoint can therefore survive lunch or evening downtime within
// the date, but cannot be relabelled as a different day's observation.
func (s *Scheduler) relationWindowEnd(tradeDate string, at time.Time) (time.Time, error) {
	local := at.In(s.location)
	day, err := time.ParseInLocation("2006-01-02", tradeDate, s.location)
	if err != nil || day.Format("2006-01-02") != tradeDate {
		return time.Time{}, fmt.Errorf("invalid relation trade date %q", tradeDate)
	}
	if local.Format("2006-01-02") != tradeDate {
		return time.Time{}, errRelationDateClosed
	}
	midnight := day.AddDate(0, 0, 1)
	if s.calendar != nil && !s.calendar.IsTradingDay(local) {
		return midnight, nil
	}
	morningOpen := day.Add(9*time.Hour + 30*time.Minute)
	morningClose := day.Add(11*time.Hour + 30*time.Minute)
	afternoonOpen := day.Add(13 * time.Hour)
	afternoonClose := day.Add(15 * time.Hour)
	switch {
	case local.Before(morningOpen):
		return morningOpen, nil
	case local.Before(morningClose):
		return time.Time{}, errRelationWindowClosed
	case local.Before(afternoonOpen):
		return afternoonOpen, nil
	case local.Before(afternoonClose):
		return time.Time{}, errRelationWindowClosed
	default:
		return midnight, nil
	}
}

func (s *Scheduler) nextRelationRetry(tradeDate string, after time.Time) *time.Time {
	local := after.In(s.location)
	if local.Format("2006-01-02") != tradeDate {
		return nil
	}
	if _, err := s.relationWindowEnd(tradeDate, local); err == nil {
		return &local
	}
	clock := local.Hour()*60 + local.Minute()
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, s.location)
	var next time.Time
	switch {
	case clock >= 9*60+30 && clock < 11*60+30:
		next = day.Add(11*time.Hour + 30*time.Minute)
	case clock >= 13*60 && clock < 15*60:
		next = day.Add(15 * time.Hour)
	default:
		return nil
	}
	return &next
}

func relationDailyJobKey(tradeDate string) string {
	return tradeDate + ":relations:daily"
}
