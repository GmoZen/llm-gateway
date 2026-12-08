package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// rateLimit identifies the caller by its x-api-key header and enforces a
// per-key token budget. It checks the budget before forwarding and charges the
// actual tokens used after the response comes back.
func rateLimit(limiter *tokenLimiter, nextHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		info := requestInfoFrom(request.Context())

		apiKey := request.Header.Get("x-api-key")
		if apiKey == "" {
			writeAPIError(writer, http.StatusUnauthorized, "authentication_error", "x-api-key header is required")
			return
		}
		info.apiKeyID = keyID(apiKey)

		allowed, wait := limiter.allow(info.apiKeyID)
		if !allowed {
			seconds := max(1, int(math.Ceil(wait.Seconds())))
			writer.Header().Set("Retry-After", strconv.Itoa(seconds))
			writeAPIError(writer, http.StatusTooManyRequests, "rate_limit_error",
				fmt.Sprintf("token budget for this API key is used up; retry in %ds", seconds))
			return
		}

		nextHandler.ServeHTTP(writer, request)

		limiter.charge(info.apiKeyID, info.inputTokens+info.outputTokens)
	})
}

// keyID returns a short fingerprint of an API key. It's safe to log and to use
// as a map key, and the original key can't be recovered from it.
func keyID(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:4])
}

// tokenLimiter is a token bucket per API key, measured in LLM tokens rather
// than requests. Each key starts with a full minute's budget, and the budget
// refills continuously.
//
// A request's cost isn't known until the response arrives (output tokens), so:
//   - allow admits a request while the key's balance is above zero
//   - charge deducts the actual tokens afterwards, which can push the balance
//     below zero; the key then waits until the refill brings it back up.
//
// Buckets are kept in memory and never evicted. That's fine for a local
// gateway; a shared store (e.g. Redis) would replace this in production.
type tokenLimiter struct {
	mu        sync.Mutex // many requests touch the map at once
	capacity  float64
	perSecond float64
	buckets   map[string]*bucket
	now       func() time.Time // replaced in tests to control time
}

type bucket struct {
	tokens  float64
	updated time.Time
}

func newTokenLimiter(tokensPerMinute int) *tokenLimiter {
	return &tokenLimiter{
		capacity:  float64(tokensPerMinute),
		perSecond: float64(tokensPerMinute) / 60,
		buckets:   make(map[string]*bucket),
		now:       time.Now,
	}
}

// allow reports whether the key may send a request now. If not, it also
// returns how long until it may.
func (l *tokenLimiter) allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.refilledBucket(key)
	if b.tokens > 0 {
		return true, 0
	}
	secondsUntilPositive := (-b.tokens + 1) / l.perSecond
	return false, time.Duration(secondsUntilPositive * float64(time.Second))
}

// charge deducts tokens the key actually used.
func (l *tokenLimiter) charge(key string, tokens int) {
	if tokens <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.refilledBucket(key).tokens -= float64(tokens)
}

// refilledBucket returns the key's bucket, topped up for the time elapsed
// since it was last touched. The caller must hold l.mu.
func (l *tokenLimiter) refilledBucket(key string) *bucket {
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.capacity, updated: now}
		l.buckets[key] = b
		return b
	}
	elapsed := now.Sub(b.updated).Seconds()
	b.tokens = min(l.capacity, b.tokens+elapsed*l.perSecond)
	b.updated = now
	return b
}
