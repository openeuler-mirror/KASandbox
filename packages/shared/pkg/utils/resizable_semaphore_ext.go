package utils

// Stats returns how much of the semaphore is held and its current limit.
func (s *AdjustableSemaphore) Stats() (used, limit int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.used, s.limit
}
