package collector

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository/sqlite"
)

func TestRelationResumeAfterRestartSkipsCompletedBoardsAndPublishesOnlyWhenComplete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relations.db")
	store, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	source := &fakeRelationSource{
		boards: map[graymarket.BoardType][]graymarket.Board{
			graymarket.BoardIndustry: {{Code: "BK001", Name: "行业一", Type: graymarket.BoardIndustry}, {Code: "BK002", Name: "行业二", Type: graymarket.BoardIndustry}},
			graymarket.BoardConcept:  {{Code: "BK101", Name: "概念一", Type: graymarket.BoardConcept}},
		},
		constituents: map[string][]graymarket.StockBoardRelation{
			"BK001": {collectorTestRelation("000001", "BK001", graymarket.BoardIndustry)},
			"BK002": {collectorTestRelation("000002", "BK002", graymarket.BoardIndustry)},
			"BK101": {collectorTestRelation("000003", "BK101", graymarket.BoardConcept)},
		},
		constituentErr: map[string]error{"BK002": errors.New("HTTP 429")},
	}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.relationReadGap = 0
	location := time.FixedZone("Asia/Shanghai", 8*60*60)
	morning := time.Date(2026, 11, 13, 7, 0, 0, 0, location)
	pinRelationNow(t, morning)
	ctx := context.Background()
	if err := service.CollectStockBoardRelations(ctx, "2026-11-13"); err == nil {
		t.Fatal("fixture should fail on the second board")
	}
	if !reflect.DeepEqual(source.requestedBoards, []string{"BK001", "BK002"}) {
		t.Fatalf("failed board was retried immediately before cooldown: %v", source.requestedBoards)
	}
	checkpoint, err := store.RelationCheckpoint(ctx, "2026-11-13")
	if err != nil || checkpoint == nil || checkpoint.CompletedBoards != 1 || checkpoint.TotalBoards != 3 || checkpoint.RelationCount != 1 {
		t.Fatalf("complete first board was not saved: checkpoint=%+v err=%v", checkpoint, err)
	}
	if members, err := store.StockBoardRelations(ctx, "000001", "2026-11-13"); err != nil || len(members) != 0 {
		t.Fatalf("partial scan became published membership: members=%v err=%v", members, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	delete(source.constituentErr, "BK002")
	// Changing the already observed board proves resume uses its saved
	// result, rather than quietly refetching the whole catalog.
	source.constituents["BK001"] = []graymarket.StockBoardRelation{collectorTestRelation("000099", "BK001", graymarket.BoardIndustry)}
	source.requestedBoards = nil
	noon := morning.Add(5 * time.Hour)
	pinRelationNow(t, noon)
	service = New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.retries, service.relationReadGap = 0, 0
	if err := service.CollectStockBoardRelations(ctx, "2026-11-13"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(source.requestedBoards, []string{"BK002", "BK101"}) {
		t.Fatalf("resume refetched a completed board: %v", source.requestedBoards)
	}
	if complete, err := store.HasSuccessfulRelationSync(ctx, "2026-11-13"); err != nil || !complete {
		t.Fatalf("completed resume was not published: %v %v", complete, err)
	}
	members, err := store.StockBoardRelations(ctx, "000001", "2026-11-13")
	if err != nil || len(members) != 1 || !members[0].DetectedAt.Equal(morning) {
		t.Fatalf("saved board observation was lost: members=%v err=%v", members, err)
	}
	if checkpoint, err := store.RelationCheckpoint(ctx, "2026-11-13"); err != nil || checkpoint != nil {
		t.Fatalf("successful publish retained duplicate checkpoint storage: %+v %v", checkpoint, err)
	}
}

func TestRelationCatalogFailureDoesNotFetchAnyConstituents(t *testing.T) {
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	source := &fakeRelationSource{
		boards:     map[graymarket.BoardType][]graymarket.Board{graymarket.BoardIndustry: {{Code: "BK001", Type: graymarket.BoardIndustry}}},
		catalogErr: errors.New("concept catalog unavailable"), errBoardType: graymarket.BoardConcept,
	}
	service := New(source, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	service.retries = 0
	pinRelationNow(t, time.Date(2026, 11, 13, 7, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*60*60)))
	if err := service.CollectStockBoardRelations(context.Background(), "2026-11-13"); err == nil || len(source.requestedBoards) != 0 {
		t.Fatalf("an incomplete catalog started constituent requests: %v %v", source.requestedBoards, err)
	}
}
