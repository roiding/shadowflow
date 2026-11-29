package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
)

type diagnosticLabelStore struct{ repository.Store }

func (diagnosticLabelStore) FutureReturnLabelsByStatus(context.Context, string, string, string, int, string) ([]repository.FutureReturnLabel, error) {
	return []repository.FutureReturnLabel{{SignalDate: "2026-11-11", TargetDate: "2026-11-12",
		RankType: graymarket.RankStock, Code: "000001", Horizon: 1, ReturnRate: -0.5,
		LabelVersion: "future-returns-unadjusted-v2", LabelStatus: "unqualified_raw_close", PathCloseDays: 1}}, nil
}

func TestLabelsExcludeUnqualifiedReturnsUntilDiagnosticOptIn(t *testing.T) {
	server, store := testServer(t, "")
	defer store.Close()
	server.store = diagnosticLabelStore{Store: store}
	for _, tc := range []struct {
		query string
		count int
	}{
		{"", 0}, {"&include_unqualified=false", 0}, {"&include_unqualified=true", 1},
	} {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet,
			"/api/v1/research/labels?trade_date=2026-11-11&horizon=1"+tc.query, nil))
		var body struct {
			Data []repository.FutureReturnLabel `json:"data"`
			Meta struct {
				UnqualifiedCount int    `json:"unqualified_count"`
				TrainingReady    bool   `json:"training_ready"`
				ReturnBasis      string `json:"return_basis"`
				ExtremaBasis     string `json:"extrema_basis"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || len(body.Data) != tc.count || body.Meta.UnqualifiedCount != 1 ||
			body.Meta.TrainingReady || body.Meta.ReturnBasis != "unadjusted_close_price_change" || body.Meta.ExtremaBasis != "daily_closes_only" {
			t.Fatalf("query %s leaked unqualified investment return: %s", tc.query, response.Body.String())
		}
	}
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/v1/research/labels?trade_date=2026-11-11&include_unqualified=maybe", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid opt-in accepted: %d", response.Code)
	}
}
