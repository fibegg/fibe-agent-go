package security

import (
	"context"
	"net/http"
	"sync"
	"time"
)

const (
	// RateLimitWindow matches @nestjs/throttler's 60,000ms TTL.
	RateLimitWindow = 60 * time.Second

	// RateLimitDefault is the global per-(route, clientIP) limit per 60s window.
	RateLimitDefault = 100
	// RateLimitPolling is the limit for high-frequency health/status routes per 60s window.
	RateLimitPolling = 600
	// RateLimitLogin is the strict limit for POST /api/auth/login per 60s window.
	RateLimitLogin = 10

	defaultMaxRateLimitEntries = 10_000
	defaultSweepInterval       = 60 * time.Second
)

type rateKey struct {
	bucket   string
	clientIP string
}

type rateWindow struct {
	count     int
	expiresAt time.Time
}

// RateLimiterOptions configures a RateLimiter.
type RateLimiterOptions struct {
	MaxEntries    int
	SweepInterval time.Duration
	Now           func() time.Time
	ClientIPFunc  func(*http.Request) string
}

// RateLimiter implements a memory-bounded per-(bucket, clientIP) fixed-window limiter
// matching @nestjs/throttler semantics with automatic expired-key sweeping.
type RateLimiter struct {
	mu            sync.Mutex
	entries       map[rateKey]rateWindow
	maxEntries    int
	sweepInterval time.Duration
	lastSweep     time.Time
	now           func() time.Time
	clientIPFunc  func(*http.Request) string
}

// NewRateLimiter creates a memory-bounded RateLimiter.
func NewRateLimiter(opts ...RateLimiterOptions) *RateLimiter {
	var o RateLimiterOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.MaxEntries <= 0 {
		o.MaxEntries = defaultMaxRateLimitEntries
	}
	if o.SweepInterval <= 0 {
		o.SweepInterval = defaultSweepInterval
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.ClientIPFunc == nil {
		o.ClientIPFunc = ClientIP
	}
	return &RateLimiter{
		entries:       make(map[rateKey]rateWindow),
		maxEntries:    o.MaxEntries,
		sweepInterval: o.SweepInterval,
		lastSweep:     o.Now(),
		now:           o.Now,
		clientIPFunc:  o.ClientIPFunc,
	}
}

// Allow checks and records one request against (bucket, clientIP) with the given limit and ttl.
func (rl *RateLimiter) Allow(bucket, clientIP string, limit int, ttl time.Duration) (allowed bool, remaining int, resetAt time.Time) {
	if limit <= 0 {
		return false, 0, rl.now()
	}
	if ttl <= 0 {
		ttl = RateLimitWindow
	}

	now := rl.now()
	key := rateKey{bucket: bucket, clientIP: clientIP}

	rl.mu.Lock()
	defer rl.mu.Unlock()

	if now.Sub(rl.lastSweep) >= rl.sweepInterval || len(rl.entries) >= rl.maxEntries {
		rl.sweepLocked(now)
	}

	win, exists := rl.entries[key]
	if !exists || !now.Before(win.expiresAt) {
		// If map is still at hard cap after sweeping expired keys, evict the soonest-to-expire entry
		// so memory remains strictly bounded even under spoofed-IP floods.
		if !exists && len(rl.entries) >= rl.maxEntries {
			rl.evictOldestLocked()
		}
		win = rateWindow{
			count:     1,
			expiresAt: now.Add(ttl),
		}
		rl.entries[key] = win
		return true, limit - 1, win.expiresAt
	}

	if win.count >= limit {
		return false, 0, win.expiresAt
	}

	win.count++
	rl.entries[key] = win
	return true, limit - win.count, win.expiresAt
}

// AllowDefault applies the 100 req / 60s default bucket.
func (rl *RateLimiter) AllowDefault(routeKey, clientIP string) bool {
	ok, _, _ := rl.Allow(routeKey, clientIP, RateLimitDefault, RateLimitWindow)
	return ok
}

// AllowPolling applies the 600 req / 60s high-frequency bucket (/api/health, /api/agent/status).
func (rl *RateLimiter) AllowPolling(routeKey, clientIP string) bool {
	ok, _, _ := rl.Allow(routeKey, clientIP, RateLimitPolling, RateLimitWindow)
	return ok
}

// AllowLogin applies the 10 req / 60s login bucket (POST /api/auth/login).
func (rl *RateLimiter) AllowLogin(clientIP string) bool {
	ok, _, _ := rl.Allow("POST:/api/auth/login", clientIP, RateLimitLogin, RateLimitWindow)
	return ok
}

// Sweep removes all expired keys as of now and returns the number of keys removed.
func (rl *RateLimiter) Sweep(now time.Time) int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.sweepLocked(now)
}

// StartPeriodicSweep runs a background sweep goroutine until ctx is canceled.
func (rl *RateLimiter) StartPeriodicSweep(ctx context.Context) {
	ticker := time.NewTicker(rl.sweepInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rl.Sweep(rl.now())
			}
		}
	}()
}

// Len returns the current number of tracked keys.
func (rl *RateLimiter) Len() int {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return len(rl.entries)
}

// Middleware wraps next with a per-(routeKey, clientIP) rate limit.
// If routeKey is empty, r.Method + ":" + r.URL.Path is used.
func (rl *RateLimiter) Middleware(routeKey string, limit int, ttl time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := routeKey
		if key == "" {
			key = r.Method + ":" + r.URL.Path
		}
		ip := rl.clientIPFunc(r)
		allowed, _, _ := rl.Allow(key, ip, limit, ttl)
		if !allowed {
			WriteRateLimitExceeded(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// WriteRateLimitExceeded writes the exact 429 ThrottlerException JSON envelope.
func WriteRateLimitExceeded(w http.ResponseWriter) {
	WriteHTTPError(w, http.StatusTooManyRequests, "ThrottlerException: Too Many Requests")
}

func (rl *RateLimiter) sweepLocked(now time.Time) int {
	removed := 0
	for k, v := range rl.entries {
		if !now.Before(v.expiresAt) {
			delete(rl.entries, k)
			removed++
		}
	}
	rl.lastSweep = now
	return removed
}

func (rl *RateLimiter) evictOldestLocked() {
	var oldestKey rateKey
	var oldestExp time.Time
	first := true
	for k, v := range rl.entries {
		if first || v.expiresAt.Before(oldestExp) {
			oldestKey = k
			oldestExp = v.expiresAt
			first = false
		}
	}
	if !first {
		delete(rl.entries, oldestKey)
	}
}
