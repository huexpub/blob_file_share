package ratelimit

import (
	"sync"
	"time"
)

// SlidingWindow provides thread-safe in-process sliding-window rate limiting.
type SlidingWindow struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func New() *SlidingWindow {
	return &SlidingWindow{
		hits: make(map[string][]time.Time),
	}
}

func (s *SlidingWindow) Hit(key string, limit int, window time.Duration) bool {
	if window <= 0 {
		window = time.Minute
	}
	now := time.Now()
	cutoff := now.Add(-window)

	s.mu.Lock()
	defer s.mu.Unlock()

	bucket := s.hits[key]
	// Trim expired entries
	i := 0
	for i < len(bucket) && bucket[i].Before(cutoff) {
		i++
	}
	if i > 0 {
		bucket = append(bucket[:0], bucket[i:]...)
	}
	if len(bucket) >= limit {
		s.hits[key] = bucket
		return false
	}
	bucket = append(bucket, now)
	s.hits[key] = bucket

	// Evict stale empty keys to prevent unbounded growth from scanners.
	if len(s.hits) > 4096 {
		for k, v := range s.hits {
			if len(v) == 0 || v[len(v)-1].Before(cutoff) {
				delete(s.hits, k)
			}
		}
	}
	return true
}

func (s *SlidingWindow) Reset(key string) {
	s.mu.Lock()
	delete(s.hits, key)
	s.mu.Unlock()
}

func (s *SlidingWindow) Clear() {
	s.mu.Lock()
	s.hits = make(map[string][]time.Time)
	s.mu.Unlock()
}
