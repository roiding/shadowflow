package main

import (
	"path/filepath"
	"testing"
)

func TestValidateRangeAllowsLaterFromAndRejectsInvalidInputsBeforeStoreOpen(t *testing.T) {
	if _, _, err := validateRange("2026-08-13", "2026-08-14"); err == nil {
		t.Fatal("expected from before startDate to fail")
	}
	if _, _, err := validateRange("2026-09-01", "2026-09-04"); err != nil {
		t.Fatalf("expected from > startDate to be allowed, got %v", err)
	}
	if _, _, err := validateRange("2026-09-04", ""); err == nil {
		t.Fatal("expected empty -to to fail")
	}
	if _, _, err := validateRange("2026-09-04", "2026-09-01"); err == nil {
		t.Fatal("expected to < from to fail")
	}

	badDB := filepath.Join(t.TempDir(), "nonexistent", "db.sqlite")
	t.Setenv("SHADOWFLOW_DATABASE_PATH", badDB)
	if err := run([]string{"-from", "2026-09-01"}); err == nil {
		t.Fatal("expected missing -to error without opening store")
	}
}
