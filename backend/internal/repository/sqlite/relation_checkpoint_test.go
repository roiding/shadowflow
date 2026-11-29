package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/roiding/shadowflow/internal/graymarket"
	"github.com/roiding/shadowflow/internal/repository"
)

func checkpointRun(t *testing.T, store *Store, id, day string) {
	t.Helper()
	if err := store.StartRelationSync(context.Background(), repository.RelationSyncRun{RunID: id, TradeDate: day, Status: repository.RunRunning, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func failCheckpointRun(t *testing.T, store *Store, id, day string) {
	t.Helper()
	finished := time.Now()
	if err := store.FailRelationSync(context.Background(), repository.RelationSyncRun{RunID: id, TradeDate: day, Status: repository.RunFailed, FinishedAt: &finished}); err != nil {
		t.Fatal(err)
	}
}

func TestRelationCheckpointBoardWriteIsAtomicAndIncompleteScanCannotStage(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	day := "2026-11-13"
	board := graymarket.Board{Code: "BK001", Type: graymarket.BoardIndustry}
	checkpointRun(t, store, "atomic", day)
	if _, err := store.PrepareRelationCheckpoint(ctx, "atomic", day, []graymarket.Board{board}); err != nil {
		t.Fatal(err)
	}
	observed := time.Date(2026, 11, 13, 7, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*60*60))
	valid := testRelation("000001", "样本", "BK001", "", graymarket.BoardIndustry, 0)
	invalid := valid
	invalid.StockCode = ""
	if err := store.SaveRelationBoardCheckpoint(ctx, "atomic", day, board, []graymarket.StockBoardRelation{valid, invalid}, observed); err == nil {
		t.Fatal("invalid second member was accepted")
	}
	checkpoint, err := store.RelationCheckpoint(ctx, day)
	if err != nil || checkpoint.CompletedBoards != 0 || checkpoint.RelationCount != 0 {
		t.Fatalf("partial DB write completed a board: %+v %v", checkpoint, err)
	}
	var rows int
	if err := store.db.QueryRow(`SELECT count(*) FROM relation_checkpoint_member`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("failed board retained a partial member list: rows=%d err=%v", rows, err)
	}
	if err := store.StageRelationCheckpoint(ctx, "atomic", day); err == nil {
		t.Fatal("incomplete checkpoint was materialized for publication")
	}
}

func TestRelationCheckpointInvalidatesChangedCatalogAndNeverReusesAnotherDate(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	day := "2026-11-13"
	board := graymarket.Board{Code: "BK001", Type: graymarket.BoardIndustry}
	checkpointRun(t, store, "first", day)
	if _, err := store.PrepareRelationCheckpoint(ctx, "first", day, []graymarket.Board{board}); err != nil {
		t.Fatal(err)
	}
	observed := time.Date(2026, 11, 13, 7, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*60*60))
	if err := store.SaveRelationBoardCheckpoint(ctx, "first", day, board, nil, observed); err != nil {
		t.Fatal(err)
	}
	failCheckpointRun(t, store, "first", day)
	checkpointRun(t, store, "changed", day)
	changed := []graymarket.Board{board, {Code: "BK101", Type: graymarket.BoardConcept}}
	completed, err := store.PrepareRelationCheckpoint(ctx, "changed", day, changed)
	if err != nil || len(completed) != 0 {
		t.Fatalf("changed catalog reused old observations: %v %v", completed, err)
	}
	failCheckpointRun(t, store, "changed", day)
	checkpointRun(t, store, "next-day", "2026-11-14")
	completed, err = store.PrepareRelationCheckpoint(ctx, "next-day", "2026-11-14", changed)
	if err != nil || len(completed) != 0 {
		t.Fatalf("another date reused observations: %v %v", completed, err)
	}
	if old, err := store.RelationCheckpoint(ctx, day); err != nil || old != nil {
		t.Fatalf("expired observation checkpoint was not discarded: %+v %v", old, err)
	}
}

func TestRelationCheckpointSurvivesLeaseRecoveryAndGuardsConcurrentOwners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	day := "2026-11-13"
	board := graymarket.Board{Code: "BK001", Type: graymarket.BoardIndustry}
	checkpointRun(t, store, "crashed", day)
	if _, err := store.PrepareRelationCheckpoint(ctx, "crashed", day, []graymarket.Board{board}); err != nil {
		t.Fatal(err)
	}
	observed := time.Date(2026, 11, 13, 7, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*60*60))
	if err := store.SaveRelationBoardCheckpoint(ctx, "crashed", day, board, nil, observed); err != nil {
		t.Fatal(err)
	}
	checkpointRun(t, store, "contender", day)
	if _, err := store.PrepareRelationCheckpoint(ctx, "contender", day, []graymarket.Board{board}); !errors.Is(err, ErrRelationCheckpointBusy) {
		t.Fatalf("two runs owned the same checkpoint: %v", err)
	}
	failCheckpointRun(t, store, "contender", day)
	if _, err := store.db.Exec(`UPDATE relation_sync_run SET lease_until=? WHERE run_id='crashed'`, formatTimestamp(time.Now().Add(-time.Minute))); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	checkpointRun(t, store, "resumed", day)
	completed, err := store.PrepareRelationCheckpoint(ctx, "resumed", day, []graymarket.Board{board})
	if err != nil || len(completed) != 1 {
		t.Fatalf("recovery deleted the complete empty-board marker: %v %v", completed, err)
	}
	if err := store.SaveRelationBoardCheckpoint(ctx, "crashed", day, board, nil, observed); !errors.Is(err, ErrRelationCheckpointLost) {
		t.Fatalf("expired owner overwrote resumed progress: %v", err)
	}
}
