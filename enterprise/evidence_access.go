package enterprise

import "context"

// AllowsFindingEvidence applies the same employee-only rule as task files to
// the legacy finding detail, which contains raw evidence and an unsigned report.
// Restricted posts use the enterprise finding/report projections instead.
func (s *Service) AllowsFindingEvidence(ctx context.Context, a Actor, findingID int64) error {
	acc, err := s.FindingAccess(ctx, a, findingID, false)
	if err != nil {
		return err
	}
	if !canEdit(acc.Role, acc.Duties, acc.Post) {
		return fail(404, "not_found", "找不到", nil)
	}
	return nil
}
