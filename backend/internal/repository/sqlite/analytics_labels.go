package sqlite

import "fmt"

const (
	labelStatusLegacyUnqualified = "legacy_unqualified"
	labelStatusQualified         = "qualified"
)

func validateLabelStatus(status string) error {
	switch status {
	case analyticsLabelStatus, analyticsUnsealedTargetStatus,
		labelStatusLegacyUnqualified, labelStatusQualified:
		return nil
	default:
		return fmt.Errorf("unsupported label status %q", status)
	}
}
