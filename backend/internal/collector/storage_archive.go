package collector

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// WithStorageArchive configures the application-owned hot/cold archival
// command. Leaving either path empty disables the lane.
func (s *Service) WithStorageArchive(script, calendar string) *Service {
	s.storageArchiveScript = strings.TrimSpace(script)
	s.storageArchiveCalendar = strings.TrimSpace(calendar)
	return s
}

// ArchiveCompletedIntraday runs the existing verified copy/commit/delete
// implementation without relying on cron or a shell service unit.
func (s *Service) ArchiveCompletedIntraday(ctx context.Context, at time.Time) error {
	if s.storageArchiveScript == "" || s.storageArchiveCalendar == "" {
		return nil
	}
	if strings.TrimSpace(s.databasePath) == "" || strings.TrimSpace(s.coldDatabasePath) == "" {
		return fmt.Errorf("storage archive requires main and cold database paths")
	}
	script, err := filepath.Abs(s.storageArchiveScript)
	if err != nil {
		return err
	}
	if info, err := os.Stat(script); err != nil || info.IsDir() {
		return fmt.Errorf("storage archive script is unavailable: %s", script)
	}
	command := exec.CommandContext(ctx, script)
	command.Dir = filepath.Dir(script)
	command.Env = append(os.Environ(),
		"SHADOWFLOW_DATABASE_PATH="+s.databasePath,
		"SHADOWFLOW_COLD_DATABASE_PATH="+s.coldDatabasePath,
		"SHADOWFLOW_CALENDAR_PATH="+s.storageArchiveCalendar,
		"SHADOWFLOW_ARCHIVE_AS_OF="+at.Format("2006-01-02"),
	)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("storage archive failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	s.logger.Info("storage archive completed", "at", at, "output", strings.TrimSpace(string(output)))
	return nil
}
