#!/usr/bin/env python3
"""Rebuild native stock 5m candles without refetching funds or retrying stocks.

The state directory holds a durable per-stock request ledger and the original
responses. Probe responses are reused by fetch/apply. A request claimed before
a crash is never sent again. Only complete 48-slot days already represented by
daily stock archives are published to the joint research table.
"""

import argparse
from concurrent.futures import FIRST_COMPLETED, ThreadPoolExecutor, wait
from contextlib import closing
from datetime import date, datetime, timedelta, timezone
from decimal import Decimal, ROUND_HALF_UP
import gzip
import hashlib
import http.client
import json
import os
from pathlib import Path
import select
import sqlite3
import tempfile
import threading
import time
import uuid

from storage_common import read_only, storage_lock, sync_directory, sync_file


ZONE = timezone(timedelta(hours=8))
VERSION = "native-stock-kline-rebuild-v1"
START_DATE = "2026-08-14"
PARSER = "stock-kline-v3-native-only"
SOURCE = "ths_kline_5m_actual"
HOST = "quota-h.10jqka.com.cn"
ENDPOINT = "/fuyao/common_hq_aggr/quote/v1/single_kline"
FIELDS = ("1", "7", "8", "9", "11", "13", "19")
MAX_BYTES = 8 << 20
MAX_BARS = 30000
PRICE_COLUMNS = ("open_price_e4", "high_price_e4", "low_price_e4", "close_price_e4",
                 "volume", "turnover", "amplitude_ppm", "change_pct_ppm",
                 "change_value_e4", "turnover_rate_ppm", "kline_available")
MONEY_COLUMNS = ("minute_index", "market", "code", "money_rank", "dark_money",
                 "regular_money", "main_money_inflow", "money_available")
QUALITY_SCHEMA = """CREATE TABLE IF NOT EXISTS stock_kline_quality (
  trade_date TEXT NOT NULL, market INTEGER NOT NULL, code TEXT NOT NULL,
  parser_version TEXT NOT NULL, validation_status TEXT NOT NULL,
  source_volume_shares_json TEXT NOT NULL, corrections_json TEXT NOT NULL,
  observed_at TEXT NOT NULL, PRIMARY KEY (trade_date,market,code),
  FOREIGN KEY (trade_date,market,code)
    REFERENCES stock_kline_source(trade_date,market,code) ON DELETE CASCADE
) WITHOUT ROWID;"""


def stamp():
    return datetime.now(timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")


def encode(value):
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"), allow_nan=False)


def emit(value):
    print(encode(value), flush=True)


def rejected_constant(value):
    raise ValueError("non-finite source number: " + value)


def decode(body):
    return json.loads(body, parse_float=Decimal, parse_constant=rejected_constant)


def number(value, *, whole=False, positive=False):
    if isinstance(value, bool) or not isinstance(value, (int, float, Decimal)):
        raise ValueError("source quantity is not numeric")
    result = Decimal(str(value))
    if (not result.is_finite() or abs(result) >= (1 << 63)
            or whole and result != result.to_integral_value()
            or positive and result <= 0):
        raise ValueError("invalid source quantity")
    return result


def scaled(value, scale):
    result = int((value * scale).to_integral_value(rounding=ROUND_HALF_UP))
    if not -(1 << 63) <= result < (1 << 63):
        raise ValueError("scaled source quantity overflows SQLite integer")
    return result


def slot(at):
    minute = at.hour * 60 + at.minute
    if at.second or at.microsecond:
        raise ValueError("source candle has a non-minute timestamp")
    if 575 <= minute <= 690 and (minute - 575) % 5 == 0:
        return (minute - 575) // 5
    if 785 <= minute <= 900 and (minute - 785) % 5 == 0:
        return 24 + (minute - 785) // 5
    raise ValueError("source candle is outside the native 5m session")


def parse_response(body, market, code, end):
    payload = decode(body)
    if payload.get("status_code") != 0 or payload.get("status_msg") != "ok":
        raise ValueError("THS native 5m business request failed")
    data = payload.get("data") or {}
    quotes = data.get("quote_data") or []
    if len(quotes) != 1:
        raise ValueError("THS native 5m must contain exactly one stock")
    quote = quotes[0]
    if quote.get("code") != code or quote.get("market") != ("17" if market == 1 else "33"):
        raise ValueError("THS native 5m stock identity mismatch")
    fields = quote.get("data_fields") or []
    if len(fields) != len(set(fields)) or not set(FIELDS).issubset(fields):
        raise ValueError("THS native 5m field contract mismatch")
    indexes = {field: fields.index(field) for field in FIELDS}
    rows = quote.get("value") or []
    if not 0 < len(rows) <= MAX_BARS:
        raise ValueError("THS native 5m response is empty or exceeds the bar budget")
    days = {}
    for row in rows:
        if len(row) != len(fields):
            raise ValueError("THS native 5m row length mismatch")
        timestamp = int(number(row[indexes["1"]], whole=True))
        if timestamp % 60000:
            raise ValueError("THS native 5m has a fractional minute")
        at = datetime.fromtimestamp(timestamp // 1000, ZONE)
        day = at.date().isoformat()
        if day > end:
            raise ValueError("THS native 5m returned a date after the requested end")
        index = slot(at)
        prices = [number(row[indexes[field]], positive=True) for field in ("7", "8", "9", "11")]
        open_price, high, low, close_price = prices
        if high < max(open_price, close_price) or low > min(open_price, close_price) or low > high:
            raise ValueError("THS native 5m raw OHLC is inconsistent")
        shares = int(number(row[indexes["13"]], whole=True))
        turnover = number(row[indexes["19"]])
        if shares < 0 or turnover < 0:
            raise ValueError("THS native 5m has negative volume or turnover")
        day_rows = days.setdefault(day, {})
        if index in day_rows:
            raise ValueError("THS native 5m has a duplicate candle")
        day_rows[index] = (*prices, shares, turnover)
    complete = {day: [rows[index] for index in range(48)]
                for day, rows in sorted(days.items()) if len(rows) == 48}
    return complete, {"bars": len(rows), "first_date": min(days), "last_date": max(days),
                      "complete_days": len(complete),
                      "partial_dates": sorted(day for day, rows in days.items() if len(rows) != 48)}


def request_body(market, code, end):
    until = datetime.fromisoformat(end + "T15:00:00").replace(tzinfo=ZONE)
    return {"code_list": [{"codes": [code], "market": "17" if market == 1 else "33"}],
            "trade_class": "intraday", "time_period": "min_5", "trade_date": -1,
            "begin_time": -1000, "end_time": int(until.timestamp()) * 1000,
            "adjust_type": "actual", "gpid": 1, "data_fields": list(FIELDS)}


def state_open(directory):
    path = Path(directory)
    path.mkdir(parents=True, exist_ok=True)
    db = sqlite3.connect(path / "state.db", timeout=10)
    db.row_factory = sqlite3.Row
    db.execute("PRAGMA synchronous=FULL")
    db.executescript("""CREATE TABLE IF NOT EXISTS meta (name TEXT PRIMARY KEY, value TEXT NOT NULL);
      CREATE TABLE IF NOT EXISTS stock_request (
        market INTEGER NOT NULL, code TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending',
        attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts BETWEEN 0 AND 1),
        started_at TEXT, fetched_at TEXT, response_sha256 TEXT, summary_json TEXT, request_json TEXT,
        rows_written INTEGER NOT NULL DEFAULT 0, missing_dates_json TEXT, error TEXT,
        PRIMARY KEY(market,code));
      CREATE TABLE IF NOT EXISTS reset_day (
        trade_date TEXT PRIMARY KEY, money_rows INTEGER NOT NULL, money_sha256 TEXT NOT NULL,
        old_kline_rows INTEGER NOT NULL, reset_at TEXT);
    """)
    if "request_json" not in {row[1] for row in db.execute("PRAGMA table_info(stock_request)")}:
        db.execute("ALTER TABLE stock_request ADD COLUMN request_json TEXT")
        db.commit()
    return db


def get_meta(state, name):
    row = state.execute("SELECT value FROM meta WHERE name=?", (name,)).fetchone()
    return json.loads(row[0]) if row else None


def set_meta(state, name, value):
    state.execute("INSERT INTO meta VALUES (?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value",
                  (name, encode(value)))
    state.commit()


def initialize(state, directory, main_path, cold_path, end=None):
    existing = get_meta(state, "config")
    if existing:
        if existing["database"] != str(Path(main_path).resolve()) or existing["cold_database"] != str(Path(cold_path).resolve()):
            raise ValueError("state directory belongs to different databases")
        existing["start"] = START_DATE
        existing["archive_dates"] = [day for day in existing["archive_dates"] if START_DATE <= day <= existing["end"]]
        set_meta(state, "config", existing)
        if existing["operation"] == "state" and not get_meta(state, "reset_complete"):
            existing["operation"] = "native5m-" + uuid.uuid4().hex[:16]
            set_meta(state, "config", existing)
        return existing
    with closing(read_only(main_path)) as main:
        end = end or main.execute("SELECT max(trade_date) FROM stock_archive_quality").fetchone()[0]
        if date.fromisoformat(end).isoformat() != end or end > datetime.now(ZONE).date().isoformat():
            raise ValueError("invalid or future end date")
        if end < START_DATE:
            raise ValueError("end date precedes the native history start")
        days = [row[0] for row in main.execute(
            "SELECT trade_date FROM stock_archive_quality WHERE trade_date>=? AND trade_date<=? ORDER BY trade_date",
            (START_DATE, end))]
        if not days:
            raise ValueError("no archived stock universe is available")
        stocks = main.execute("""SELECT DISTINCT market,code FROM rank_snapshot
          WHERE snapshot_kind='daily_close' AND rank_type='stock' AND quote_available=1 AND trade_date<=?
          AND NOT (market=0 AND code LIKE '92%') ORDER BY market,code""", (end,)).fetchall()
    if not stocks or not days:
        raise ValueError("no eligible stock archive candidates")
    config = {"version": VERSION, "operation": "native5m-" + uuid.uuid4().hex[:16],
              "database": str(Path(main_path).resolve()), "cold_database": str(Path(cold_path).resolve()),
              "start": START_DATE, "end": end, "archive_dates": days, "created_at": stamp(), "source": SOURCE,
              "http_attempts_per_stock": 1, "stocks": len(stocks)}
    state.executemany("INSERT INTO stock_request(market,code) VALUES (?,?)", stocks)
    state.execute("INSERT INTO meta VALUES ('config',?)", (encode(config),))
    state.commit()
    return config


def response_path(directory, market, code):
    return Path(directory) / "responses" / f"{market}-{code}.json.gz"


class SendLimiter:
    def __init__(self, interval):
        self.interval, self.next_send, self.lock = interval, 0.0, threading.Lock()

    def wait(self):
        with self.lock:
            delay = max(0.0, self.next_send - time.monotonic())
            self.next_send = max(time.monotonic(), self.next_send) + self.interval
        if delay:
            time.sleep(delay)


_KEEPALIVE_LOCAL = threading.local()
_KEEPALIVE_LOCK = threading.Lock()
_KEEPALIVE_CONNS = []


def _socket_closed_or_dirty(sock):
    if sock is None:
        return True
    try:
        readable, _, exceptional = select.select([sock], [], [sock], 0)
        return bool(readable or exceptional)
    except (OSError, ValueError, TypeError):
        return True


def _acquire_https_connection(timeout):
    conn = getattr(_KEEPALIVE_LOCAL, "connection", None)
    if conn is not None and getattr(_KEEPALIVE_LOCAL, "timeout", None) == timeout:
        if conn.sock is not None and not _socket_closed_or_dirty(conn.sock):
            return conn
        try:
            conn.close()
        except Exception:
            pass
    conn = http.client.HTTPSConnection(HOST, timeout=timeout)
    _KEEPALIVE_LOCAL.connection = conn
    _KEEPALIVE_LOCAL.timeout = timeout
    with _KEEPALIVE_LOCK:
        _KEEPALIVE_CONNS.append(conn)
    return conn


def _discard_https_connection(conn):
    if getattr(_KEEPALIVE_LOCAL, "connection", None) is conn:
        _KEEPALIVE_LOCAL.connection = None
    try:
        conn.close()
    except Exception:
        pass


def _close_all_https_connections():
    with _KEEPALIVE_LOCK:
        conns = list(_KEEPALIVE_CONNS)
        _KEEPALIVE_CONNS.clear()
    _KEEPALIVE_LOCAL.connection = None
    for conn in conns:
        try:
            conn.close()
        except Exception:
            pass


def fetch_one(directory, market, code, end, limiter, timeout):
    # http.client does not follow redirects or retry a request. Do not replace
    # this with a retrying Session, supplier router, or transport adapter.
    # A thread-local keep-alive connection is reused only when its transport is
    # healthy prior to sending; a claimed stock is never retried.
    limiter.wait()
    connection = _acquire_https_connection(timeout)
    try:
        connection.request("POST", ENDPOINT, body=encode(request_body(market, code, end)).encode(),
                           headers={"Content-Type": "application/json", "Accept": "application/json",
                                    "Connection": "keep-alive"})
        response = connection.getresponse()
        http_status = response.status
        body = response.read(MAX_BYTES + 1)
        if len(body) > MAX_BYTES:
            _discard_https_connection(connection)
            raise ValueError("THS native 5m response exceeds the body budget")
        if getattr(response, "will_close", False) or connection.sock is None:
            _discard_https_connection(connection)
    except BaseException:
        _discard_https_connection(connection)
        raise
    output = response_path(directory, market, code)
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=output.parent, delete=False) as handle:
        temporary = Path(handle.name)
        with gzip.GzipFile(fileobj=handle, mode="wb", compresslevel=3, mtime=0) as packed:
            packed.write(body)
        handle.flush()
        os.fsync(handle.fileno())
    os.replace(temporary, output)
    sync_directory(output.parent)
    if http_status != 200:
        raise ValueError(f"THS native 5m returned HTTP {http_status}")
    _, summary = parse_response(body, market, code, end)
    return {"fetched_at": stamp(), "sha256": hashlib.sha256(body).hexdigest(), "summary": summary}


def fetch(state, directory, config, *, codes=None, workers=2, interval=0.5, timeout=20):
    # A crash can occur after the original response became durable but before
    # its ledger update. Reconcile the file locally; never issue another HTTP.
    for row in state.execute("SELECT market,code FROM stock_request WHERE status='sending'").fetchall():
        cached = response_path(directory, row["market"], row["code"])
        if not cached.is_file():
            continue
        with gzip.open(cached, "rb") as handle:
            body = handle.read(MAX_BYTES + 1)
        _, summary = parse_response(body, row["market"], row["code"], config["end"])
        fetched_at = datetime.fromtimestamp(cached.stat().st_mtime, timezone.utc).isoformat().replace("+00:00", "Z")
        state.execute("""UPDATE stock_request SET status='fetched',fetched_at=?,response_sha256=?,summary_json=?
          WHERE market=? AND code=?""", (fetched_at, hashlib.sha256(body).hexdigest(), encode(summary), row["market"], row["code"]))
        state.commit()
    candidates = state.execute("SELECT market,code FROM stock_request WHERE status='pending' ORDER BY market,code").fetchall()
    if codes:
        candidates = [row for row in candidates if row["code"] in codes]
    limiter = SendLimiter(interval)
    completed, failures, pending = 0, 0, iter(candidates)
    def claim(executor, item):
        market, code = item["market"], item["code"]
        changed = state.execute("""UPDATE stock_request SET status='sending',attempts=1,started_at=?,request_json=?
          WHERE market=? AND code=? AND status='pending' AND attempts=0""",
                                (stamp(), encode(request_body(market, code, config["end"])), market, code)).rowcount
        state.commit()  # Durable BEFORE the first network send.
        if changed != 1:
            raise ValueError("stock request was already claimed")
        return executor.submit(fetch_one, directory, market, code, config["end"], limiter, timeout), (market, code)
    try:
        with ThreadPoolExecutor(max_workers=workers) as executor:
            active = dict(claim(executor, item) for item in [next(pending, None) for _ in range(workers)] if item is not None)
            while active:
                ready, _ = wait(active, return_when=FIRST_COMPLETED)
                for future in ready:
                    market, code = active.pop(future)
                    try:
                        result = future.result()
                        state.execute("""UPDATE stock_request SET status='fetched',fetched_at=?,response_sha256=?,summary_json=?
                          WHERE market=? AND code=?""", (result["fetched_at"], result["sha256"], encode(result["summary"]), market, code))
                        completed += 1
                        if codes:
                            emit({"probe": code, "market": market, "http_attempts": 1, **result})
                    except Exception as error:
                        state.execute("UPDATE stock_request SET status='failed',error=? WHERE market=? AND code=?",
                                      (str(error)[:300], market, code))
                        failures += 1
                        cached = response_path(directory, market, code)
                        if cached.is_file():
                            with gzip.open(cached, "rb") as handle:
                                body = handle.read(MAX_BYTES + 1)
                            state.execute("UPDATE stock_request SET response_sha256=?,fetched_at=? WHERE market=? AND code=?",
                                          (hashlib.sha256(body).hexdigest(), stamp(), market, code))
                        emit({"failed_stock": code, "market": market, "http_attempts": 1, "error": str(error)[:300]})
                    state.commit()
                    if (completed + failures) % 50 == 0:
                        emit({"fetch_completed": completed, "fetch_failed": failures, "remaining": len(candidates) - completed - failures})
                    item = next(pending, None)
                    if item is not None:
                        next_future, identity = claim(executor, item)
                        active[next_future] = identity
    finally:
        _close_all_https_connections()
    return {"fetched": completed, "failed": failures, "new_attempts": len(candidates)}


def money_fingerprint(main, day):
    digest, count = hashlib.sha256(), 0
    columns = ",".join(MONEY_COLUMNS)
    for row in main.execute(f"SELECT {columns} FROM stock_research_5m WHERE trade_date=? ORDER BY minute_index,market,code", (day,)):
        digest.update(("|".join(map(str, row)) + "\n").encode())
        count += 1
    return count, digest.hexdigest()


def reset(state, config, backup):
    from backup_pair import check_checksum
    import tarfile
    if not get_meta(state, "backup"):
        check_checksum(backup)
        with tarfile.open(backup, "r:") as archive:
            with archive.extractfile("manifest.json") as handle:
                manifest = json.load(handle)
        if manifest.get("version") != "shadowflow-hot-cold-backup-v1" or set(manifest.get("databases", {})) != {"main", "cold"}:
            raise ValueError("a completed paired backup is required")
        set_meta(state, "backup", {"path": str(Path(backup).resolve()), "manifest": manifest})
    if get_meta(state, "reset_complete"):
        return {"status": "already_reset"}
    if config.get("start") != START_DATE or any(day < START_DATE or day > config["end"] for day in config["archive_dates"]):
        raise ValueError("reset dates must be inside the configured native history window")
    with storage_lock(config["database"], timeout=120), closing(sqlite3.connect(config["database"], timeout=10)) as main:
        main.execute("PRAGMA foreign_keys=ON")
        main.execute("PRAGMA cache_size=-8192")
        main.execute(QUALITY_SCHEMA)
        main.commit()
        for day in config["archive_dates"]:
            marker = "native_kline_reset:" + config["operation"] + ":" + day
            if main.execute("SELECT 1 FROM database_maintenance WHERE name=?", (marker,)).fetchone():
                continue
            main.execute("BEGIN IMMEDIATE")
            try:
                rows, fingerprint = money_fingerprint(main, day)
                # The rollback test above already proved marker persistence is
                # outside the database transaction. Upgrade it only after this
                # day's mutation commits, otherwise a failed attempt masks a
                # valid reset that a crash would otherwise resume correctly.
                main.execute("DELETE FROM database_maintenance WHERE name=?", (marker,))
                old_klines = main.execute("SELECT count(*) FROM stock_research_5m WHERE trade_date=? AND kline_available=1", (day,)).fetchone()[0]
                saved = state.execute("SELECT money_rows,money_sha256 FROM reset_day WHERE trade_date=?", (day,)).fetchone()
                if saved and (saved[0], saved[1]) != (rows, fingerprint):
                    raise ValueError("stock funds changed since the reset checkpoint: " + day)
                state.execute("INSERT OR IGNORE INTO reset_day VALUES (?,?,?,?,NULL)", (day, rows, fingerprint, old_klines))
                state.commit()
                main.execute("UPDATE stock_research_5m SET " + ",".join(column + "=0" for column in PRICE_COLUMNS) + " WHERE trade_date=?", (day,))
                main.execute("DELETE FROM stock_kline_quality WHERE trade_date=?", (day,))
                main.execute("DELETE FROM stock_kline_source WHERE trade_date=?", (day,))
                invalidate_generated_analytics(main, day)
                now = stamp()
                main.execute("UPDATE stock_archive_quality SET kline_rows=0,kline_archived_at=NULL,updated_at=? WHERE trade_date=?", (now, day))
                row = main.execute("SELECT validation_errors_json,expected_stock_kline_rows FROM daily_archive_manifest WHERE trade_date=?", (day,)).fetchone()
                existing_errors = json.loads(row[0] or "[]") if row else []
                # Older manifests allowed SQL NULL, which Python's json
                # decoder also returns as None. Treat both as no evidence.
                if existing_errors is None:
                    existing_errors = []
                if not isinstance(existing_errors, list) or not all(isinstance(item, str) for item in existing_errors):
                    raise ValueError("daily archive validation errors are malformed: " + day)
                errors = [item for item in existing_errors
                          if not item.startswith(("stock five-minute kline rows:", "stock kline provenance rows:"))]
                if row:
                    errors.append(f"stock five-minute kline rows: expected {row[1]}, got 0")
                    main.execute("""UPDATE daily_archive_manifest SET status='incomplete',stock_kline_rows=0,
                      kline_source_counts_json='{}',validation_errors_json=?,completed_at=NULL,updated_at=? WHERE trade_date=?""",
                                 (encode(sorted(errors)), now, day))
                # Retain immutable old revision metadata, but quarantine the
                # current binding until the native replacement is sealed.
                main.execute("INSERT INTO database_maintenance(name,completed_at) VALUES (?,?)", (marker, now))
                main.commit()
            except BaseException:
                main.rollback()
                raise
            state.execute("UPDATE reset_day SET reset_at=? WHERE trade_date=?", (now, day))
            state.commit()
            main.execute("PRAGMA wal_checkpoint(TRUNCATE)")
            emit({"reset_date": day, "kline_rows_cleared": old_klines, "fund_rows_preserved": rows, "fund_sha256": fingerprint})
        remaining = main.execute(
            "SELECT count(*) FROM stock_research_5m WHERE trade_date BETWEEN ? AND ? AND (kline_available<>0 OR "
            + " OR ".join(column + "<>0" for column in PRICE_COLUMNS[:-1]) + ")",
            (config["start"], config["end"])).fetchone()[0]
        if remaining:
            raise ValueError(f"reset left {remaining} stock candle rows")
    set_meta(state, "reset_complete", stamp())
    return {"status": "reset_complete", "dates": len(config["archive_dates"])}


def normalized_day(rows, daily):
    previous = Decimal(str(daily["previous_close"]))
    if previous <= 0:
        raise ValueError("daily candidate has no usable previous close")
    same = lambda left, right: abs(left - Decimal(str(right))) <= Decimal("0.0001")
    status = "daily_ohlc_verified" if (same(rows[0][0], daily["open_price"]) and same(max(row[1] for row in rows), daily["high_price"])
              and same(min(row[2] for row in rows), daily["low_price"]) and same(rows[-1][3], daily["close_price"])) else "daily_ohlc_mismatch"
    values, shares, cumulative, last_lots = [], [], 0, 0
    for index, (open_price, high, low, close_price, volume, turnover) in enumerate(rows):
        cumulative += volume
        lots = (cumulative + 50) // 100
        bucket_lots, last_lots = lots - last_lots, lots
        rate = Decimal(str(daily["turnover_rate"])) * bucket_lots / int(daily["volume"]) if daily["volume"] > 0 else Decimal(0)
        values.append((index, scaled(open_price, 10000), scaled(high, 10000), scaled(low, 10000), scaled(close_price, 10000),
                       bucket_lots, int(turnover), scaled((high-low)/previous, 1000000),
                       scaled((close_price-previous)/previous, 1000000), scaled(close_price-previous, 10000), scaled(rate, 1000000)))
        shares.append(volume)
        previous = close_price
    return values, shares, status


def apply_cached(state, directory, config):
    if not get_meta(state, "reset_complete"):
        raise ValueError("finish the paired backup and full candle reset before applying")
    total, missing, published_dates = 0, 0, set()
    with storage_lock(config["database"], timeout=120), closing(sqlite3.connect(config["database"], timeout=10)) as main:
        main.row_factory = sqlite3.Row
        main.execute("PRAGMA foreign_keys=ON")
        main.execute("PRAGMA cache_size=-8192")
        candidates = state.execute("SELECT * FROM stock_request WHERE status='fetched' ORDER BY market,code").fetchall()
        for candidate_index, candidate in enumerate(candidates):
            market, code = candidate["market"], candidate["code"]
            with gzip.open(response_path(directory, market, code), "rb") as handle:
                body = handle.read(MAX_BYTES + 1)
            if len(body) > MAX_BYTES or hashlib.sha256(body).hexdigest() != candidate["response_sha256"]:
                raise ValueError("cached source checksum mismatch for " + code)
            days, _ = parse_response(body, market, code, config["end"])
            daily_rows = main.execute("""SELECT trade_date,previous_close,open_price,high_price,low_price,close_price,volume,turnover_rate
              FROM rank_snapshot WHERE snapshot_kind='daily_close' AND rank_type='stock' AND market=? AND code=?
              AND quote_available=1 AND trade_date BETWEEN ? AND ? ORDER BY trade_date""",
                (market, code, config["start"], config["end"])).fetchall()
            absent, written = [], 0
            main.execute("BEGIN IMMEDIATE")
            try:
                for daily in daily_rows:
                    day = daily["trade_date"]
                    if day not in days:
                        absent.append(day)
                        continue
                    values, shares, status = normalized_day(days[day], daily)
                    # UPDATE only the candle columns: the original row keys,
                    # funds, rankings and availability flags stay identical.
                    count = main.execute("SELECT count(*) FROM stock_research_5m WHERE trade_date=? AND market=? AND code=?", (day, market, code)).fetchone()[0]
                    if count != 48:
                        absent.append(day)
                        continue
                    main.executemany("""UPDATE stock_research_5m SET open_price_e4=?,high_price_e4=?,low_price_e4=?,close_price_e4=?,
                      volume=?,turnover=?,amplitude_ppm=?,change_pct_ppm=?,change_value_e4=?,turnover_rate_ppm=?,kline_available=1
                      WHERE trade_date=? AND minute_index=? AND market=? AND code=?""",
                                     [(*value[1:], day, value[0], market, code) for value in values])
                    main.execute("""INSERT INTO stock_kline_source
                      (trade_date,market,code,source,point_count,parser_version,fetched_at,run_id) VALUES (?,?,?,?,48,?,?,?)
                      ON CONFLICT(trade_date,market,code) DO UPDATE SET source=excluded.source,point_count=48,
                      parser_version=excluded.parser_version,fetched_at=excluded.fetched_at,run_id=excluded.run_id""",
                                 (day, market, code, SOURCE, PARSER, candidate["fetched_at"], config["operation"]))
                    main.execute("""INSERT INTO stock_kline_quality VALUES (?,?,?,?,?,?,'[]',?)
                      ON CONFLICT(trade_date,market,code) DO UPDATE SET parser_version=excluded.parser_version,
                      validation_status=excluded.validation_status,source_volume_shares_json=excluded.source_volume_shares_json,
                      corrections_json='[]',observed_at=excluded.observed_at""",
                                 (day, market, code, PARSER, status, encode(shares), candidate["fetched_at"]))
                    written += 48
                    published_dates.add(day)
                main.commit()
            except BaseException:
                main.rollback()
                raise
            state.execute("UPDATE stock_request SET status='applied',rows_written=?,missing_dates_json=? WHERE market=? AND code=?",
                          (written, encode(absent), market, code))
            state.commit()
            total += written
            missing += len(absent)
            if candidate_index % 50 == 0:
                emit({"applied_stock": code, "rows_written": total, "missing_stock_days": missing})
        # Every update is now committed. Recompute each affected day once
        # from the production rows instead of doing hundreds of manifest scans
        # per stock. A day with any missing expected stock stays incomplete;
        # reset_incomplete_dates removes it from the current archive.
        for day in sorted(published_dates):
            main.execute("BEGIN IMMEDIATE")
            try:
                expected_stocks = main.execute(
                    "SELECT expected_kline_stocks FROM stock_archive_quality WHERE trade_date=?",
                    (day,)).fetchone()[0]
                close_rows, close_available, kline_rows = main.execute("""SELECT
                  count(*),coalesce(sum(quote_available),0),
                  (SELECT count(*) FROM stock_research_5m WHERE trade_date=? AND kline_available=1)
                  FROM rank_snapshot WHERE trade_date=? AND snapshot_kind='daily_close' AND rank_type='stock'""",
                    (day, day)).fetchone()
                if close_rows != expected_stocks or close_available != expected_stocks:
                    raise ValueError("stock close coverage changed during native kline apply: " + day)
                if kline_rows > expected_stocks * 48:
                    raise ValueError("stock kline coverage exceeds its archive expectation: " + day)
                # A partial date keeps its measured row count but cannot carry
                # kline_archived_at. The following incomplete-date reset also
                # clears the current binding and generated analytics.
                now = stamp()
                expected_kline_rows = expected_stocks * 48
                archived_at = now if kline_rows == expected_kline_rows else None
                main.execute("UPDATE stock_archive_quality SET kline_rows=?,kline_archived_at=?,updated_at=? WHERE trade_date=?",
                             (kline_rows, archived_at, now, day))
                manifest_row = main.execute(
                    "SELECT validation_errors_json,expected_stock_kline_rows FROM daily_archive_manifest WHERE trade_date=?",
                    (day,),
                ).fetchone()
                if manifest_row is not None:
                    existing_errors = json.loads(manifest_row[0] or "[]")
                    if existing_errors is None:
                        existing_errors = []
                    if not isinstance(existing_errors, list) or not all(isinstance(item, str) for item in existing_errors):
                        raise ValueError("daily archive validation errors are malformed: " + day)
                    errors = [
                        item for item in existing_errors
                        if not item.startswith(("stock five-minute kline rows:", "stock kline provenance rows:"))
                    ]
                    source_counts = dict(
                        main.execute(
                            "SELECT source,count(*) FROM stock_kline_source WHERE trade_date=? GROUP BY source ORDER BY source",
                            (day,),
                        ).fetchall()
                    )
                    manifest_expected = manifest_row[1] if manifest_row[1] else expected_kline_rows
                    if kline_rows != manifest_expected:
                        errors.append(f"stock five-minute kline rows: expected {manifest_expected}, got {kline_rows}")
                    provenance_rows = sum(source_counts.values())
                    if kline_rows > 0 and provenance_rows != expected_stocks:
                        errors.append(f"stock kline provenance rows: expected {expected_stocks}, got {provenance_rows}")
                    errors = sorted(errors)
                    manifest_status = "complete" if not errors and kline_rows == manifest_expected else "incomplete"
                    completed_at = now if manifest_status == "complete" else None
                    main.execute(
                        """UPDATE daily_archive_manifest
                           SET status=?,stock_kline_rows=?,expected_stock_kline_rows=?,
                               kline_source_counts_json=?,validation_errors_json=?,
                               completed_at=?,updated_at=?
                           WHERE trade_date=?""",
                        (manifest_status, kline_rows, manifest_expected, encode(source_counts),
                         encode(errors), completed_at, now, day),
                    )
                main.commit()
            except BaseException:
                main.rollback()
                raise
        main.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    return {"new_rows_written": total, "missing_stock_days": missing}


def verify(state, config):
    result = {"funds_preserved": True, "dates": [], "request_counts": {}, "failed_stocks": [], "unrequested_stocks": 0}
    with closing(read_only(config["database"])) as main:
        for baseline in state.execute("SELECT * FROM reset_day ORDER BY trade_date"):
            actual = money_fingerprint(main, baseline["trade_date"])
            if actual != (baseline["money_rows"], baseline["money_sha256"]):
                raise ValueError("stock funds fingerprint changed for " + baseline["trade_date"])
            result["dates"].append({"trade_date": baseline["trade_date"], "fund_rows": actual[0], "fund_sha256": actual[1],
                                    "kline_rows": main.execute("SELECT count(*) FROM stock_research_5m WHERE trade_date=? AND kline_available=1", (baseline["trade_date"],)).fetchone()[0]})
        result["sources"] = dict(main.execute(
            "SELECT source,count(*) FROM stock_kline_source WHERE trade_date BETWEEN ? AND ? GROUP BY source",
            (config["start"], config["end"])))
        if any(source != SOURCE for source in result["sources"]):
            raise ValueError("a non-native or unexpected candle source survived the rebuild")
    result["request_counts"] = dict(state.execute("SELECT attempts,count(*) FROM stock_request GROUP BY attempts"))
    result["failed_stocks"] = [dict(row) for row in state.execute("SELECT market,code,status,error FROM stock_request WHERE status IN ('failed','sending')")]
    result["unrequested_stocks"] = state.execute("SELECT count(*) FROM stock_request WHERE status='pending'").fetchone()[0]
    result["first_native_date"] = min((json.loads(row[0])["first_date"] for row in state.execute("SELECT summary_json FROM stock_request WHERE summary_json IS NOT NULL")), default=None)
    set_meta(state, "verification", result)
    return result


def invalidate_generated_analytics(main, day):
    rows = main.execute("SELECT revision_id FROM daily_archive_current WHERE trade_date=?", (day,)).fetchall()
    for (revision_id,) in rows:
        main.execute("DELETE FROM daily_feature WHERE revision_id=?", (revision_id,))
        main.execute("DELETE FROM daily_feature_set WHERE revision_id=?", (revision_id,))
        main.execute("DELETE FROM future_return_label WHERE signal_revision_id=? OR target_revision_id=?",
                     (revision_id, revision_id))
    main.execute("DELETE FROM daily_archive_current WHERE trade_date=?", (day,))


def reset_incomplete_dates(state, config):
    if not get_meta(state, "reset_complete"):
        raise ValueError("generate daily archive reports before resetting incomplete days")
    days = set()
    for row in state.execute("SELECT missing_dates_json FROM stock_request WHERE status='applied'"):
        days.update(json.loads(row[0] or "[]"))
    # A failed request is final under the one-attempt contract and contributes
    # no stock K-line for any target date. A successful response that omits a
    # date behaves identically; both make that date's market-wide coverage
    # incomplete. Losing dates here would publish a partial archive.
    failed = state.execute("SELECT count(*) FROM stock_request WHERE status IN ('failed','sending')").fetchone()[0]
    if failed:
        days.update(config["archive_dates"])
    if not days:
        return {"status": "no_incomplete_stock_days"}
    with storage_lock(config["database"], timeout=120), closing(sqlite3.connect(config["database"], timeout=10)) as main:
        main.execute("PRAGMA foreign_keys=ON")
        main.execute("PRAGMA cache_size=-8192")
        main.execute("BEGIN IMMEDIATE")
        try:
            for day in sorted(days):
                marker = "native_kline_incomplete_reset:" + config["operation"] + ":" + day
                if main.execute("SELECT 1 FROM database_maintenance WHERE name=?", (marker,)).fetchone():
                    continue
                main.execute("INSERT INTO database_maintenance(name,completed_at) VALUES (?,?)", (marker, stamp()))
                # Delete the generated reports only after their source date
                # has become incomplete. Other dates are untouched.
                invalidate_generated_analytics(main, day)
                main.execute("UPDATE daily_archive_manifest SET status='incomplete',stock_kline_rows=0,"
                             "expected_stock_kline_rows=0,kline_source_counts_json='{}',"
                             "validation_errors_json=?,completed_at=NULL,updated_at=? WHERE trade_date=?",
                             (encode([f"daily history starts after 2026-08-14: {day}"]), stamp(), day))
                main.execute("DELETE FROM daily_archive_current WHERE trade_date=?", (day,))
                # Keep every fund/rank value and its row keys, but clear all
                # stock candle fields and provenance. A partial native day is
                # not publishable just because other stocks returned data.
                main.execute("UPDATE stock_research_5m SET " + ",".join(column + "=0" for column in PRICE_COLUMNS)
                             + " WHERE trade_date=?", (day,))
                main.execute("DELETE FROM stock_kline_quality WHERE trade_date=?", (day,))
                main.execute("DELETE FROM stock_kline_source WHERE trade_date=?", (day,))
                # Retain the date's fund rows and measured coverage so the
                # missing-stock history remains auditable, but never report a
                # partial day as an archived stock K-line day.
                main.execute("""UPDATE stock_archive_quality SET kline_rows=0,
                  kline_archived_at=NULL,updated_at=? WHERE trade_date=?""", (stamp(), day))
            main.commit()
        except BaseException:
            main.rollback()
            raise
        main.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    return {"status": "incomplete_dates_reset", "dates": sorted(days)}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=("init", "probe", "reset", "fetch", "apply",
                                            "reset-incomplete-dates", "verify", "status"))
    parser.add_argument("--state-dir", type=Path, required=True)
    parser.add_argument("--database", type=Path)
    parser.add_argument("--cold-database", type=Path)
    parser.add_argument("--end")
    parser.add_argument("--codes", default="000001,600000")
    parser.add_argument("--backup", type=Path)
    parser.add_argument("--workers", type=int, default=2)
    parser.add_argument("--interval", type=float, default=0.5)
    parser.add_argument("--timeout", type=int, default=20)
    parser.add_argument("--apply", action="store_true")
    args = parser.parse_args()
    os.umask(0o077)
    if not 1 <= args.workers <= 4 or not 0.25 <= args.interval <= 60 or not 5 <= args.timeout <= 60:
        parser.error("worker, interval or timeout is outside the maintenance limits")
    if hasattr(os, "nice"):
        os.nice(10)
    with closing(state_open(args.state_dir)) as state:
        config = get_meta(state, "config")
        if args.command == "init":
            if not args.database or not args.cold_database:
                parser.error("init requires the existing main and cold databases")
            emit(initialize(state, args.state_dir, args.database, args.cold_database, args.end))
            return
        if not config or config.get("version") != VERSION:
            parser.error("initialize this operation first")
        if args.command in ("reset", "apply", "reset-incomplete-dates") and not args.apply:
            parser.error("reset/apply/reset-incomplete-dates require --apply")
        if args.command == "probe":
            emit(fetch(state, args.state_dir, config, codes=set(args.codes.split(",")), workers=1, interval=args.interval, timeout=args.timeout))
        elif args.command == "reset":
            if not args.backup:
                parser.error("reset requires --backup pointing to a completed paired bundle")
            emit(reset(state, config, args.backup))
        elif args.command == "fetch":
            if not get_meta(state, "reset_complete"):
                parser.error("reset all old stock candles before starting the bulk fetch")
            emit(fetch(state, args.state_dir, config, workers=args.workers, interval=args.interval, timeout=args.timeout))
        elif args.command == "apply":
            emit(apply_cached(state, args.state_dir, config))
        elif args.command == "reset-incomplete-dates":
            emit(reset_incomplete_dates(state, config))
        elif args.command == "verify":
            emit(verify(state, config))
        else:
            emit({"config": config, "reset_complete": get_meta(state, "reset_complete"),
                  "requests": dict(state.execute("SELECT status,count(*) FROM stock_request GROUP BY status")),
                  "rows_written": state.execute("SELECT sum(rows_written) FROM stock_request").fetchone()[0]})


if __name__ == "__main__":
    main()
