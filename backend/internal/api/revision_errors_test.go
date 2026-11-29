package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
)

type unavailableRevisionStore struct {
	repository.Store
	err error
}

func (s unavailableRevisionStore) StockResearchRevisionSeries(context.Context, string, string) ([]graymarket.StockResearchPoint, error) {
	return nil, s.err
}

func TestRawRevisionReportsUnavailableSeparatelyFromUnknown(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("superseded: %w", repository.ErrRevisionUnavailable), http.StatusConflict, "revision_not_materialized"},
		{fmt.Errorf("unknown: %w", repository.ErrNotFound), http.StatusNotFound, "not_found"},
	} {
		server.store = unavailableRevisionStore{Store: store, err: tc.err}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet,
			"/api/v1/stocks/000001/research-5m?trade_date=2026-11-13&revision_id=old", nil))
		if response.Code != tc.status || !strings.Contains(response.Body.String(), `"code":"`+tc.code+`"`) {
			t.Fatalf("status=%d body=%s; want %d %s", response.Code, response.Body.String(), tc.status, tc.code)
		}
	}
}
