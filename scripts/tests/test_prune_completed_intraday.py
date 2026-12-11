from contextlib import closing
from datetime import datetime
from pathlib import Path
import sqlite3
import sys
import tempfile
import unittest

from fixtures import SCRIPTS

sys.path.insert(0, str(SCRIPTS))
import prune_completed_intraday as prune


SCHEMA = """
CREATE TABLE rank_intraday_work (trade_date TEXT,rank_type TEXT,code TEXT);
CREATE TABLE raw_response (snapshot_at TEXT,snapshot_kind TEXT,rank_type TEXT,body BLOB);
"""
LONG_TERM = """
CREATE TABLE research_quality (trade_date TEXT,rank_type TEXT,expected_research INTEGER,collected_research INTEGER,
 expected_daily_close INTEGER,collected_daily_close INTEGER,missing_research_json TEXT,missing_daily_close_json TEXT);
CREATE TABLE rank_snapshot (trade_date TEXT,snapshot_kind TEXT,rank_type TEXT,market INTEGER,code TEXT,money_available INTEGER);
CREATE TABLE board_money_5m (trade_date TEXT,rank_type TEXT,market INTEGER,code TEXT,snapshot_at TEXT,money_available INTEGER);
CREATE TABLE stock_research_5m (dark_money INTEGER,kline_available INTEGER);
"""


class PruneTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="prune-board-test-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.main, self.cold = self.root / "main.db", self.root / "cold.db"
        for path in (self.main, self.cold):
            with closing(sqlite3.connect(path)) as db, db:
                db.executescript(SCHEMA + (LONG_TERM if path == self.main else ""))
                for kind in prune.KINDS:
                    db.execute("INSERT INTO rank_intraday_work VALUES ('2026-11-13',?,'BK001')", (kind,))
                    db.execute("INSERT INTO raw_response VALUES ('2026-11-13T01:31:00Z','research_5m',?,?)", (kind, b"minute"))
                db.execute("INSERT INTO raw_response VALUES ('2026-11-13T08:30:00Z','daily_close','stock',?)", (b"preserve",))
                if path == self.main:
                    db.execute("INSERT INTO stock_research_5m VALUES (-12345,0)")
                    for kind in prune.KINDS:
                        db.execute("INSERT INTO research_quality VALUES ('2026-11-13',?,48,48,1,1,'[]','[]')", (kind,))
                        db.execute("INSERT INTO rank_snapshot VALUES ('2026-11-13','daily_close',?,90,'BK001',1)", (kind,))
                        for clock in prune.CLOCKS:
                            at = datetime.fromisoformat("2026-11-13T" + clock).replace(tzinfo=prune.ZONE).isoformat()
                            db.execute("INSERT INTO board_money_5m VALUES ('2026-11-13',?,90,'BK001',?,1)", (kind, at))

    def test_completed_board_parts_are_pruned_from_both_stores_despite_missing_stock_klines(self):
        result = prune.prune(self.main, self.cold, "2026-11-14", apply=True)
        self.assertEqual(result["deleted_work_rows"], 4)
        self.assertEqual(result["deleted_raw_rows"], 4)
        with closing(sqlite3.connect(self.main)) as db:
            self.assertEqual(db.execute("SELECT dark_money,kline_available FROM stock_research_5m").fetchone(), (-12345, 0))
            self.assertEqual(db.execute("SELECT count(*) FROM board_money_5m").fetchone()[0], 96)
            self.assertEqual(db.execute("SELECT count(*) FROM raw_response").fetchone()[0], 1)
        self.assertEqual(prune.prune(self.main, self.cold, "2026-11-14", apply=True)["parts"], [])

    def test_incomplete_concept_does_not_block_complete_industry(self):
        with closing(sqlite3.connect(self.main)) as db, db:
            db.execute("DELETE FROM board_money_5m WHERE rank_type='concept' AND snapshot_at LIKE '%09:35%'")
        result = prune.prune(self.main, self.cold, "2026-11-14", apply=True)
        self.assertEqual([part["rank_type"] for part in result["parts"]], ["industry"])
        for path in (self.main, self.cold):
            with closing(sqlite3.connect(path)) as db:
                self.assertEqual(db.execute("SELECT rank_type FROM rank_intraday_work").fetchall(), [("concept",)])

    def test_equal_counts_with_invalid_slots_or_wrong_board_identity_are_not_complete(self):
        with closing(sqlite3.connect(self.main)) as db, db:
            db.execute("UPDATE board_money_5m SET snapshot_at='2026-11-13T09:36:00+08:00' WHERE rank_type='industry' AND snapshot_at LIKE '%09:35%'")
            db.execute("UPDATE board_money_5m SET market=91 WHERE rank_type='concept' AND snapshot_at LIKE '%09:35%'")
        result = prune.prune(self.main, self.cold, "2026-11-14", apply=True)
        self.assertEqual(result["parts"], [])
        self.assertEqual(len(result["retained_parts"]), 2)

    def test_dry_run_and_current_day_preserve_every_minute(self):
        self.assertEqual(prune.prune(self.main, self.cold, "2026-11-13", apply=True)["parts"], [])
        result = prune.prune(self.main, self.cold, "2026-11-14")
        self.assertEqual(result["status"], "dry_run")
        with closing(sqlite3.connect(self.main)) as db:
            self.assertEqual(db.execute("SELECT count(*) FROM rank_intraday_work").fetchone()[0], 2)

    def test_null_or_empty_missing_daily_close_json_is_accepted_when_collected(self):
        with closing(sqlite3.connect(self.main)) as db, db:
            db.execute("UPDATE research_quality SET missing_daily_close_json=NULL WHERE rank_type='industry'")
            db.execute("UPDATE research_quality SET missing_daily_close_json='null' WHERE rank_type='concept'")
        result = prune.prune(self.main, self.cold, "2026-11-14", apply=True)
        self.assertEqual(result["deleted_work_rows"], 4)
        self.assertEqual(result["deleted_raw_rows"], 4)


if __name__ == "__main__":
    unittest.main()
