package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/roiding/shadowflow/internal/limitup"
)

type darkMoneyEndpointSource struct {
	calls     int
	tradeDate string
	codes     []string
	at        time.Time
	result    map[string]limitup.LiveDarkMoney
	err       error
}

func (source *darkMoneyEndpointSource) ReadLiveDarkMoney(
	_ context.Context,
	tradeDate string,
	codes []string,
	at time.Time,
) (map[string]limitup.LiveDarkMoney, error) {
	source.calls++
	source.tradeDate = tradeDate
	source.codes = append([]string(nil), codes...)
	source.at = at
	return source.result, source.err
}

func darkMoneyTestRouter(server *Server) http.Handler {
	router := chi.NewRouter()
	router.Get("/api/v1/limit-up/stocks/{code}/dark-money", server.limitUpTodayDarkMoney)
	return router
}

func TestTodayDarkMoneyReadsOneClickedStock(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	at := time.Date(2026, 11, 6, 10, 40, 0, 0, server.location)
	source := &darkMoneyEndpointSource{result: map[string]limitup.LiveDarkMoney{
		"000003": {
			Code: "000003", Available: true, DarkMoney: 12_345_600,
			SnapshotAt: at, FetchedAt: at.Add(time.Second),
		},
	}}
	server.limitUpDarkMoney = source
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/limit-up/stocks/000003/dark-money?trade_date=2026-11-06&at=10:40", nil)
	server.Handler().ServeHTTP(response, request)
	var payload struct {
		Data struct {
			Code       string     `json:"code"`
			Available  bool       `json:"available"`
			DarkMoney  *float64   `json:"dark_money"`
			SnapshotAt *time.Time `json:"snapshot_at"`
			FetchedAt  *time.Time `json:"fetched_at"`
		} `json:"data"`
		Meta struct {
			Status                string     `json:"status"`
			At                    *time.Time `json:"at"`
			LogicalReads          int        `json:"logical_reads"`
			LogicalQuoteWork      int        `json:"logical_quote_work"`
			PhysicalAttempts      *int       `json:"physical_http_attempts"`
			PhysicalAttemptsKnown bool       `json:"physical_http_attempts_known"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || source.calls != 1 || source.tradeDate != "2026-11-06" ||
		len(source.codes) != 1 || source.codes[0] != "000003" || !source.at.Equal(at) ||
		payload.Data.Code != "000003" || !payload.Data.Available ||
		payload.Data.DarkMoney == nil || *payload.Data.DarkMoney != 12_345_600 ||
		payload.Data.SnapshotAt == nil || !payload.Data.SnapshotAt.Equal(at) ||
		payload.Data.FetchedAt == nil || !payload.Data.FetchedAt.Equal(at.Add(time.Second)) ||
		payload.Meta.Status != "ready" || payload.Meta.At == nil || !payload.Meta.At.Equal(at) ||
		payload.Meta.LogicalReads != 1 || payload.Meta.LogicalQuoteWork != 0 ||
		payload.Meta.PhysicalAttempts != nil ||
		payload.Meta.PhysicalAttemptsKnown {
		t.Fatalf("unexpected on-demand dark-money response: code=%d body=%s source=%+v", response.Code, response.Body.String(), source)
	}
	var dataKeys map[string]json.RawMessage
	var keyEnvelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &keyEnvelope); err != nil {
		t.Fatal(err)
	}
	dataKeys = keyEnvelope.Data
	for _, forbidden := range []string{"dark_money_pct", "turnover", "turnover_rate"} {
		if _, exists := dataKeys[forbidden]; exists {
			t.Fatalf("on-demand dark money must not invent %s: %s", forbidden, response.Body.String())
		}
	}
}

func TestTodayDarkMoneyRejectsInvalidBoundariesAndUnavailableRows(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	source := &darkMoneyEndpointSource{}
	server.limitUpDarkMoney = source
	handler := darkMoneyTestRouter(server)
	for _, target := range []string{
		"/api/v1/limit-up/stocks/abc/dark-money?trade_date=2026-11-06&at=10:40",
		"/api/v1/limit-up/stocks/000003/dark-money?trade_date=2026-11-06&at=10:41",
		"/api/v1/limit-up/stocks/000003/dark-money?trade_date=2026-11-06&at=12:00",
		"/api/v1/limit-up/stocks/000003/dark-money?trade_date=2026-11-06",
		"/api/v1/limit-up/stocks/000003/dark-money?trade_date=2026-11-06&at=10:40&unexpected=x",
		"/api/v1/limit-up/stocks/000003/dark-money?trade_date=2099-01-01&at=10:40",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("invalid request %s returned %d: %s", target, response.Code, response.Body.String())
		}
	}
	if source.calls != 0 {
		t.Fatalf("invalid input must not make a dark-money read: %d", source.calls)
	}

	source.result = map[string]limitup.LiveDarkMoney{}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/v1/limit-up/stocks/000003/dark-money?trade_date=2026-11-06&at=10:40", nil))
	var payload struct {
		Data map[string]json.RawMessage `json:"data"`
		Meta struct {
			Status string `json:"status"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || payload.Meta.Status != "unavailable" ||
		string(payload.Data["code"]) != `"000003"` || string(payload.Data["available"]) != `false` {
		t.Fatalf("missing dark money must be an explicit unavailable result: %d %s", response.Code, response.Body.String())
	}
	for _, key := range []string{"dark_money", "snapshot_at", "fetched_at"} {
		if _, exists := payload.Data[key]; exists {
			t.Fatalf("unavailable dark money must omit %s: %s", key, response.Body.String())
		}
	}

	source.err = errors.New("upstream EOF")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/v1/limit-up/stocks/000003/dark-money?trade_date=2026-11-06&at=10:40", nil))
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || payload.Meta.Status != "failed" {
		t.Fatalf("a failed optional dark-money read must keep the local result: %d %s", response.Code, response.Body.String())
	}
}

func TestLatestCompletedDarkMoneyBucketFloorsClockAndStopsBeforeOpen(t *testing.T) {
	location := limitup.Shanghai()
	cases := []struct {
		now  time.Time
		want string
	}{
		{time.Date(2026, 11, 6, 9, 34, 59, 999, location), ""},
		{time.Date(2026, 11, 6, 9, 35, 0, 0, location), "2026-11-06T09:35:00+08:00"},
		{time.Date(2026, 11, 6, 9, 39, 59, 999, location), "2026-11-06T09:35:00+08:00"},
		{time.Date(2026, 11, 6, 11, 31, 0, 0, location), "2026-11-06T11:30:00+08:00"},
		{time.Date(2026, 11, 6, 13, 9, 0, 0, location), "2026-11-06T13:05:00+08:00"},
		{time.Date(2026, 11, 6, 15, 0, 59, 0, location), "2026-11-06T15:00:00+08:00"},
		{time.Date(2026, 11, 6, 15, 1, 0, 0, location), "2026-11-06T15:00:00+08:00"},
	}
	for _, test := range cases {
		got := latestCompletedDarkMoneyBucket(test.now)
		if test.want == "" {
			if !got.IsZero() {
				t.Fatalf("expected no bucket at %s, got %s", test.now, got)
			}
			continue
		}
		want, _ := time.Parse(time.RFC3339, test.want)
		if !got.Equal(want) {
			t.Fatalf("bucket at %s = %s, want %s", test.now, got, want)
		}
	}
}
