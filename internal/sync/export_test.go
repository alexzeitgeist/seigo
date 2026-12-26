package sync

import "time"

// SetClock replaces the clock of a service under test.
func (service *Service) SetClock(now func() time.Time) {
	service.now = now
}
