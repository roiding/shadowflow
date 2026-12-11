package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/roiding/shadowflow/internal/repository/sqlite"
	"github.com/roiding/shadowflow/internal/tradingcalendar"
)

func newSecurityServer(t *testing.T, options Options) (*Server, func()) {
	t.Helper()
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	calendar, err := tradingcalendar.Load(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(store, calendar, slog.New(slog.NewTextHandler(os.Stderr, nil)), options)
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	return server, func() { store.Close() }
}

func TestBearerTokenProtectsAPIAndMetrics(t *testing.T) {
	server, closeStore := newSecurityServer(t, Options{APIToken: "secret"})
	defer closeStore()
	handler := server.Handler()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API: got %d", response.Code)
	}
	request = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated metrics: got %d", response.Code)
	}
	for _, target := range []string{"/health/live", "/health/ready"} {
		request = httptest.NewRequest(http.MethodGet, target, nil)
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("%s expected public: got %d", target, response.Code)
		}
	}
	request = httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
	request.Header.Set("Authorization", "Bearer wrong")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: got %d", response.Code)
	}
	request.Header.Set("Authorization", "Bearer secret")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("valid token: got %d body=%s", response.Code, response.Body.String())
	}
}

func TestRateLimiterReturns429(t *testing.T) {
	server, closeStore := newSecurityServer(t, Options{NormalRatePerMinute: 1})
	defer closeStore()
	handler := server.Handler()
	targets := []int{}
	var retryAfter string
	for range 2 {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/trading-days?from=2026-08-01&to=2026-08-02", nil))
		targets = append(targets, response.Code)
		if response.Code == http.StatusTooManyRequests {
			retryAfter = response.Header().Get("Retry-After")
		}
	}
	if targets[0] != http.StatusOK || targets[1] != http.StatusTooManyRequests {
		t.Fatalf("rate limits: %v", targets)
	}
	if retryAfter != "60" {
		t.Fatalf("Retry-After=%q, want 60 for 1 req/min bucket", retryAfter)
	}
}

func TestRateLimiterCapsBucketMapAndRoutesLightweightLimitUpToNormalBucket(t *testing.T) {
	limiter := newRateLimiter(60)
	for index := 0; index < maxRateLimiterBuckets+32; index++ {
		limiter.allow("client-" + string(rune(index+1)))
	}
	limiter.mu.Lock()
	size := len(limiter.buckets)
	limiter.mu.Unlock()
	if size > maxRateLimiterBuckets {
		t.Fatalf("bucket count=%d exceeds cap %d", size, maxRateLimiterBuckets)
	}

	server, closeStore := newSecurityServer(t, Options{NormalRatePerMinute: 120, ScanRatePerMinute: 1})
	defer closeStore()
	handler := server.Handler()
	// Exhaust the 1-token scan bucket via /limit-up/overview.
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/overview?as_of=2026-08-03", nil))
	secondScan := httptest.NewRecorder()
	handler.ServeHTTP(secondScan, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/overview?as_of=2026-08-03", nil))
	if secondScan.Code != http.StatusTooManyRequests {
		t.Fatalf("expected second scan route to hit 429, got %d", secondScan.Code)
	}
	// Lightweight limit-up quality must still pass under the normal bucket.
	light := httptest.NewRecorder()
	handler.ServeHTTP(light, httptest.NewRequest(http.MethodGet, "/api/v1/limit-up/quality?trade_date=2026-08-03", nil))
	if light.Code != http.StatusOK {
		t.Fatalf("lightweight /limit-up/quality throttled by scan bucket: %d %s", light.Code, light.Body.String())
	}
}

func TestBearerSchemeIsCaseInsensitive(t *testing.T) {
	server, closeStore := newSecurityServer(t, Options{APIToken: "secret"})
	defer closeStore()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
	request.Header.Set("Authorization", "bearer secret")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("lowercase bearer scheme: got %d body=%s", response.Code, response.Body.String())
	}
}

func TestAuthenticatedResponsesDisableCaching(t *testing.T) {
	server, closeStore := newSecurityServer(t, Options{APIToken: "secret"})
	defer closeStore()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control=%q, want no-store", got)
	}
}

func TestAuthenticationIsDisabledByDefault(t *testing.T) {
	server, closeStore := newSecurityServer(t, Options{})
	defer closeStore()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/system/status", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code == http.StatusUnauthorized {
		t.Fatal("authentication should be disabled unless explicitly enabled")
	}
}

func TestRateLimiterDoesNotTrustForwardedForFromClients(t *testing.T) {
	server, closeStore := newSecurityServer(t, Options{NormalRatePerMinute: 1})
	defer closeStore()
	handler := server.Handler()
	first := httptest.NewRequest(http.MethodGet, "/api/v1/trading-days?from=2026-08-01&to=2026-08-02", nil)
	first.Header.Set("X-Forwarded-For", "198.51.100.1")
	firstResponse := httptest.NewRecorder()
	handler.ServeHTTP(firstResponse, first)
	second := httptest.NewRequest(http.MethodGet, "/api/v1/trading-days?from=2026-08-01&to=2026-08-02", nil)
	second.Header.Set("X-Forwarded-For", "198.51.100.2")
	secondResponse := httptest.NewRecorder()
	handler.ServeHTTP(secondResponse, second)
	if firstResponse.Code != http.StatusOK || secondResponse.Code != http.StatusTooManyRequests {
		t.Fatalf("untrusted forwarded IP bypassed limiter: first=%d second=%d", firstResponse.Code, secondResponse.Code)
	}
}
