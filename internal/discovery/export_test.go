package discovery

import "time"

// SetFailedRunBackoff shortens the wait after a failed run for tests.
func (s *Service) SetFailedRunBackoff(d time.Duration) { s.failedRunBackoff = d }
