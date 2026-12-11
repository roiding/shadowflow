from contextlib import closing
from datetime import datetime, timedelta
from decimal import Decimal
import gzip
import hashlib
import json
from pathlib import Path
import sqlite3
import sys
import tarfile
import tempfile
import unittest
from unittest import mock

from fixtures import SCRIPTS

sys.path.insert(0, str(SCRIPTS))
import native_kline_rebuild as rebuild


SCHEMA = """
CREATE TABLE rank_snapshot (trade_date TEXT,snapshot_kind TEXT,rank_type TEXT,market INTEGER,code TEXT,
 quote_available INTEGER,previous_close REAL,open_price REAL,high_price REAL,low_price REAL,close_price REAL,
 volume INTEGER,turnover_rate REAL);
CREATE TABLE stock_research_5m (trade_date TEXT NOT NULL,minute_index INTEGER NOT NULL,market INTEGER NOT NULL,code TEXT NOT NULL,
 money_rank INTEGER NOT NULL,dark_money INTEGER NOT NULL,regular_money INTEGER NOT NULL,main_money_inflow INTEGER NOT NULL,
 money_available INTEGER NOT NULL,open_price_e4 INTEGER DEFAULT 0,high_price_e4 INTEGER DEFAULT 0,low_price_e4 INTEGER DEFAULT 0,
 close_price_e4 INTEGER DEFAULT 0,volume INTEGER DEFAULT 0,turnover INTEGER DEFAULT 0,amplitude_ppm INTEGER DEFAULT 0,
 change_pct_ppm INTEGER DEFAULT 0,change_value_e4 INTEGER DEFAULT 0,turnover_rate_ppm INTEGER DEFAULT 0,kline_available INTEGER DEFAULT 0,
 PRIMARY KEY(trade_date,minute_index,market,code)) WITHOUT ROWID;
CREATE TABLE stock_archive_quality (trade_date TEXT PRIMARY KEY,expected_kline_stocks INTEGER,kline_rows INTEGER,
 kline_archived_at TEXT,updated_at TEXT);
CREATE TABLE stock_kline_source (trade_date TEXT,market INTEGER,code TEXT,source TEXT,point_count INTEGER,parser_version TEXT,
 fetched_at TEXT,run_id TEXT,PRIMARY KEY(trade_date,market,code));
CREATE TABLE daily_archive_manifest (trade_date TEXT PRIMARY KEY,status TEXT,stock_kline_rows INTEGER,expected_stock_kline_rows INTEGER,
 kline_source_counts_json TEXT,validation_errors_json TEXT,completed_at TEXT,updated_at TEXT);
CREATE TABLE database_maintenance (name TEXT PRIMARY KEY,completed_at TEXT);
CREATE TABLE daily_archive_current (trade_date TEXT PRIMARY KEY,revision_id TEXT NOT NULL,updated_at TEXT NOT NULL);
CREATE TABLE daily_feature_set (revision_id TEXT PRIMARY KEY,trade_date TEXT,feature_version TEXT,source_revisions_json TEXT,
 calendar_window_json TEXT,generated_at TEXT);
CREATE TABLE daily_feature (revision_id TEXT,trade_date TEXT,rank_type TEXT,market INTEGER,code TEXT);
CREATE TABLE future_return_label (signal_revision_id TEXT,target_revision_id TEXT,signal_date TEXT,target_date TEXT,
 horizon INTEGER,rank_type TEXT,market INTEGER,code TEXT);
"""


def payload(day="2026-11-13", *, market="33", code="000001"):
    values = []
    for index in range(48):
        minute = 575 + index * 5 if index < 24 else 785 + (index-24) * 5
        at = datetime.fromisoformat(day).replace(hour=minute//60, minute=minute%60, tzinfo=rebuild.ZONE)
        values.append([int(at.timestamp()) * 1000, 10, 11, 9, 10, 151 if index % 2 == 0 else 0, 1500])
    return {"status_code": 0, "status_msg": "ok", "data": {"quote_data": [
        {"market": market, "code": code, "data_fields": list(rebuild.FIELDS), "value": values}]}}


class NativeRebuildTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="native-kline-test-")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.main, self.cold = self.root / "main.db", self.root / "cold.db"
        with closing(sqlite3.connect(self.main)) as db, db:
            db.executescript(SCHEMA)
            db.execute("INSERT INTO rank_snapshot VALUES ('2026-11-13','daily_close','stock',0,'000001',1,10,10,11,9,10,1000,0.02)")
            db.execute("INSERT INTO stock_archive_quality VALUES ('2026-11-13',1,48,'old','old')")
            db.execute("INSERT INTO daily_archive_manifest VALUES ('2026-11-13','complete',48,48,'{}','[]','old','old')")
            db.execute("INSERT INTO stock_kline_source VALUES ('2026-11-13',0,'000001','stock_trends_1m_241',48,'old','old','old')")
            db.execute("INSERT INTO daily_archive_current VALUES ('2026-11-13','old-revision','old')")
            db.execute("INSERT INTO daily_feature_set VALUES ('old-revision','2026-11-13','old','[]','[]','old')")
            db.execute("INSERT INTO daily_feature VALUES ('old-revision','2026-11-13','stock',0,'000001')")
            db.execute("INSERT INTO future_return_label VALUES ('old-revision','old-revision','2026-11-13','2026-11-13',1,'stock',0,'000001')")
            for index in range(48):
                db.execute("INSERT INTO stock_research_5m VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
                           ("2026-11-13", index, 0, "000001", index+1, -123-index, 20+index, -40, 1,
                            999, 999, 999, 999, 999, 999, 999, 999, 999, 999, 1))
        with closing(sqlite3.connect(self.cold)) as db:
            db.execute("CREATE TABLE cold_marker(value TEXT)")
        self.directory = self.root / "operation"
        self.state = rebuild.state_open(self.directory)
        self.addCleanup(self.state.close)
        self.config = rebuild.initialize(self.state, self.directory, self.main, self.cold)

    def backup(self):
        directory = self.root / "packed"
        directory.mkdir()
        (directory / "manifest.json").write_text(json.dumps({"version": "shadowflow-hot-cold-backup-v1", "databases": {"main": {}, "cold": {}}}))
        output = self.root / "backup.bundle.tar"
        with tarfile.open(output, "w") as archive:
            archive.add(directory / "manifest.json", arcname="manifest.json")
        Path(str(output) + ".sha256").write_text(hashlib.sha256(output.read_bytes()).hexdigest() + "  backup.bundle.tar\n")
        return output

    def cache(self):
        body = json.dumps(payload()).encode()
        path = rebuild.response_path(self.directory, 0, "000001")
        path.parent.mkdir()
        with gzip.open(path, "wb") as handle:
            handle.write(body)
        self.state.execute("UPDATE stock_request SET status='fetched',attempts=1,fetched_at=?,response_sha256=?",
                           (rebuild.stamp(), hashlib.sha256(body).hexdigest()))
        self.state.commit()

    def test_reset_and_native_apply_preserve_every_fund_value(self):
        with closing(rebuild.read_only(self.main)) as db:
            before = rebuild.money_fingerprint(db, "2026-11-13")
        self.cache()
        rebuild.reset(self.state, self.config, self.backup())
        rebuild.apply_cached(self.state, self.directory, self.config)
        result = rebuild.verify(self.state, self.config)
        self.assertTrue(result["funds_preserved"])
        self.assertEqual(result["request_counts"], {1: 1})
        with closing(rebuild.read_only(self.main)) as db:
            self.assertEqual(rebuild.money_fingerprint(db, "2026-11-13"), before)
            rows = db.execute("SELECT open_price_e4,volume,kline_available FROM stock_research_5m ORDER BY minute_index").fetchall()
            self.assertEqual(rows[0], (100000, 2, 1))
            self.assertEqual(rows[1], (100000, 0, 1))
            self.assertEqual(db.execute("SELECT source FROM stock_kline_source").fetchone()[0], rebuild.SOURCE)
            self.assertEqual(db.execute("SELECT count(*) FROM daily_archive_current").fetchone()[0], 0)
            self.assertEqual(db.execute("SELECT count(*) FROM daily_feature_set").fetchone()[0], 0)
            self.assertEqual(db.execute("SELECT count(*) FROM daily_feature").fetchone()[0], 0)
            self.assertEqual(db.execute("SELECT count(*) FROM future_return_label").fetchone()[0], 0)
            manifest = db.execute(
                "SELECT status,stock_kline_rows,expected_stock_kline_rows,kline_source_counts_json,validation_errors_json "
                "FROM daily_archive_manifest WHERE trade_date='2026-11-13'"
            ).fetchone()
            self.assertEqual(manifest, ("complete", 48, 48, '{"ths_kline_5m_actual":1}', "[]"))
        # A repeated reset after prices were published must not erase them.
        self.assertEqual(rebuild.reset(self.state, self.config, self.root / "missing.tar")["status"], "already_reset")
        self.assertEqual(rebuild.apply_cached(self.state, self.directory, self.config)["new_rows_written"], 0)

    def test_keepalive_connection_reused_and_never_retries_claimed_stock(self):
        self.state.execute("INSERT INTO stock_request(market,code) VALUES (0,'000002')")
        self.state.commit()
        created = []

        class FakeResponse:
            status = 200
            will_close = False

            def __init__(self, code):
                self._body = json.dumps(payload(code=code)).encode()

            def read(self, _limit=None):
                return self._body

        class FakeConn:
            def __init__(self, host, timeout=None):
                self.host = host
                self.timeout = timeout
                self.sock = None
                self.requests = []
                self.closed = False
                created.append(self)

            def request(self, method, path, body=None, headers=None):
                code = json.loads(body.decode())["code_list"][0]["codes"][0]
                self.requests.append(code)
                self.sock = object()
                if code == "000002":
                    raise ConnectionResetError("peer reset")
                self._last_code = code

            def getresponse(self):
                return FakeResponse(self._last_code)

            def close(self):
                self.closed = True
                self.sock = None

        with mock.patch.object(rebuild.http.client, "HTTPSConnection", FakeConn), \
                mock.patch.object(rebuild, "_socket_closed_or_dirty", return_value=False):
            summary = rebuild.fetch(self.state, self.directory, self.config, workers=1, interval=0.0)
        self.assertEqual(summary, {"fetched": 1, "failed": 1, "new_attempts": 2})
        self.assertEqual(len(created), 1)
        self.assertEqual(created[0].requests, ["000001", "000002"])
        self.assertTrue(created[0].closed)
        statuses = dict(self.state.execute("SELECT code,status FROM stock_request").fetchall())
        self.assertEqual(statuses, {"000001": "fetched", "000002": "failed"})

    def test_failed_requests_and_successful_probes_are_not_sent_again(self):
        fake_result = {"fetched_at": rebuild.stamp(), "sha256": "abc", "summary": {"first_date": "2026-01-14"}}
        with mock.patch.object(rebuild, "fetch_one", return_value=fake_result) as send:
            rebuild.fetch(self.state, self.directory, self.config, codes={"000001"}, workers=1)
            rebuild.fetch(self.state, self.directory, self.config, workers=1)
            self.assertEqual(send.call_count, 1)
        self.state.execute("UPDATE stock_request SET status='failed'")
        self.state.commit()
        with mock.patch.object(rebuild, "fetch_one") as send:
            rebuild.fetch(self.state, self.directory, self.config, workers=1)
            send.assert_not_called()

    def test_interrupted_claim_without_response_is_not_retried(self):
        self.state.execute("UPDATE stock_request SET status='sending',attempts=1")
        self.state.commit()
        with mock.patch.object(rebuild, "fetch_one") as send:
            rebuild.fetch(self.state, self.directory, self.config, workers=1)
            send.assert_not_called()

    def test_corrupted_cached_response_cannot_modify_funds_or_publish_prices(self):
        self.cache()
        rebuild.reset(self.state, self.config, self.backup())
        with gzip.open(rebuild.response_path(self.directory, 0, "000001"), "wb") as handle:
            handle.write(b"{}")
        with self.assertRaisesRegex(ValueError, "checksum mismatch"):
            rebuild.apply_cached(self.state, self.directory, self.config)
        with closing(rebuild.read_only(self.main)) as db:
            self.assertEqual(db.execute("SELECT sum(kline_available) FROM stock_research_5m").fetchone()[0], 0)

    def test_partial_days_and_conflicting_daily_quotes_are_never_synthesized(self):
        source = payload()
        source["data"]["quote_data"][0]["value"].pop()
        days, summary = rebuild.parse_response(json.dumps(source), 0, "000001", "2026-11-13")
        self.assertEqual(days, {})
        self.assertEqual(summary["partial_dates"], ["2026-11-13"])
        raw, _ = rebuild.parse_response(json.dumps(payload()), 0, "000001", "2026-11-13")
        daily = {"previous_close": 10, "open_price": 10.5, "high_price": 11, "low_price": 9,
                 "close_price": 10, "volume": 1000, "turnover_rate": 0.02}
        values, shares, status = rebuild.normalized_day(raw["2026-11-13"], daily)
        self.assertEqual(status, "daily_ohlc_mismatch")
        self.assertEqual(values[0][1], 100000)
        self.assertEqual(shares[1], 0)

    def test_wrong_identity_duplicate_slots_and_invalid_ohlc_are_rejected(self):
        for mutate in (
            lambda quote: quote.update(code="000002"),
            lambda quote: quote["value"].append(quote["value"][0]),
            lambda quote: quote["value"][0].__setitem__(2, 8),
            lambda quote: quote["value"][0].__setitem__(5, -1),
        ):
            source = payload()
            mutate(source["data"]["quote_data"][0])
            with self.assertRaises(ValueError):
                rebuild.parse_response(json.dumps(source), 0, "000001", "2026-11-13")


if __name__ == "__main__":
    unittest.main()
