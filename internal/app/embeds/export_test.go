package embeds

// BucketCountForTest exposes the number of live rate-limit buckets.
func BucketCountForTest(l *RateLimiter) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}
