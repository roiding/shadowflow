package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const maxRateLimiterBuckets = 4096

func bearerMiddleware(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return bearerAuth(token, next)
	}
}

func bearerAuth(token string, next http.Handler) http.Handler {
	// Compare fixed-length digests: ConstantTimeCompare short-circuits on
	// length mismatch, which leaks the token length through timing.
	expected := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		parts := strings.Fields(authorization)
		presented := [32]byte{}
		if len(parts) == 2 {
			presented = sha256.Sum256([]byte(parts[1]))
		}
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") ||
			subtle.ConstantTimeCompare(presented[:], expected[:]) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized", "a valid bearer token is required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type clientBucket struct {
	tokens   float64
	lastFill time.Time
}

type rateLimiter struct {
	mu      sync.Mutex
	limit   float64
	burst   float64
	buckets map[string]*clientBucket
	lastGC  time.Time
}

func newRateLimiter(perMinute int) *rateLimiter {
	if perMinute <= 0 {
		perMinute = 120
	}
	// Burst well below the per-minute budget: a full-minute burst let one
	// client fire 120 concurrent heavy reads instantly, which is exactly the
	// memory-amplification pattern the limiter exists to prevent.
	burst := perMinute / 4
	if burst < 1 {
		burst = 1
	}
	return &rateLimiter{
		limit:   float64(perMinute) / 60,
		burst:   float64(burst),
		buckets: make(map[string]*clientBucket),
		lastGC:  time.Now(),
	}
}

func (l *rateLimiter) allow(key string) (bool, int) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.lastGC) > time.Minute || len(l.buckets) >= maxRateLimiterBuckets {
		for id, bucket := range l.buckets {
			if now.Sub(bucket.lastFill) > 10*time.Minute {
				delete(l.buckets, id)
			}
		}
		l.lastGC = now
	}
	bucket := l.buckets[key]
	if bucket == nil {
		for len(l.buckets) >= maxRateLimiterBuckets {
			var oldestKey string
			var oldestTime time.Time
			for id, item := range l.buckets {
				if oldestKey == "" || item.lastFill.Before(oldestTime) {
					oldestKey = id
					oldestTime = item.lastFill
				}
			}
			if oldestKey == "" {
				break
			}
			delete(l.buckets, oldestKey)
		}
		bucket = &clientBucket{tokens: l.burst, lastFill: now}
		l.buckets[key] = bucket
	}
	bucket.tokens += now.Sub(bucket.lastFill).Seconds() * l.limit
	if bucket.tokens > l.burst {
		bucket.tokens = l.burst
	}
	bucket.lastFill = now
	if bucket.tokens < 1 {
		retryAfter := 1
		if l.limit > 0 {
			needed := 1.0 - bucket.tokens
			if wait := int(math.Ceil(needed / l.limit)); wait > retryAfter {
				retryAfter = wait
			}
		}
		return false, retryAfter
	}
	bucket.tokens--
	return true, 0
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limiterClientKey resolves the rate-limit bucket key. X-Forwarded-For is
// only consulted when the direct peer is inside the configured trusted proxy
// network; the rightmost address in the header is the one that proxy
// appended and therefore the only hop it vouches for.
func limiterClientKey(r *http.Request, trustedProxy *net.IPNet) string {
	direct := clientIP(r)
	if trustedProxy == nil {
		return direct
	}
	ip := net.ParseIP(direct)
	if ip == nil || !trustedProxy.Contains(ip) {
		return direct
	}
	forwarded := r.Header.Get("X-Forwarded-For")
	if forwarded == "" {
		return direct
	}
	parts := strings.Split(forwarded, ",")
	candidate := strings.TrimSpace(parts[len(parts)-1])
	if net.ParseIP(candidate) == nil {
		return direct
	}
	return candidate
}

func requestTimeout(duration time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.TimeoutHandler(next, duration, `{"error":{"code":"timeout","message":"request timed out"}}`)
	}
}

// Install inside the timeout handler so an expired HTTP response does not
// release the slot before its scan goroutine has actually stopped.
func scanConcurrencyGate() func(http.Handler) http.Handler {
	slots := make(chan struct{}, 1)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				next.ServeHTTP(w, r)
			default:
				w.Header().Set("Retry-After", "1")
				writeError(w, http.StatusServiceUnavailable, "scan_busy", "another focus scan is running")
			}
		})
	}
}

func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/metrics" {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
