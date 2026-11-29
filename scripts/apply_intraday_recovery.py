#!/usr/bin/env python3
"""Restore available board funding points from archived intraday work rows.

This repairs only explicitly named industry/concept dates. It copies the
48 five-minute boundary observations and overlays their 15:00 money fields
onto matching daily-close rows. It never changes stock tables and never marks
a partial code universe complete.
"""

import argparse
from contextlib import closing
from datetime import date, datetime, time, timedelta, timezone
import hashlib
import json
from pathlib import Path
import sqlite3

from storage_common import distinct_paths, read_only, storage_lock


SHANGHAI = timezone(timedelta(hours=8))
UTC = timezone.utc
KINDS = ("industry", "concept")
DARKTRADE_CONTRACT = "darktrade:version=101,cver=100,sortflag=6,desc=1"
DARKTRADETICK_CONTRACT = "darktradetick:version=100,cver=11.2.6,points=48"
STOCK_KLINE_CONTRACT = "stock-kline:klt=5,fqt=0|ths:single_kline,min_5,actual"
PARSER_VERSION = "shadowflow-archive-v2"
MINUTE_CLOCKS = [f"{n // 60:02d}:{n % 60:02d}"
                 for start, end in ((571, 690), (781, 900))
                 for n in range(start, end + 1)]
RESEARCH_CLOCKS = [f"{n // 60:02d}:{n % 60:02d}"
                   for start, end in ((575, 690), (785, 900))
                   for n in range(start, end + 1, 5)]

SOURCE_FIELDS = (
    "run_id", "snapshot_at", "trade_date", "rank_type", "rank", "market", "code", "name",
    "money_available", "dark_money", "regular_money", "main_money_inflow", "dark_activity",
    "dark_inflow_ratio", "up_count", "flat_count", "down_count", "leader_name", "leader_code",
    "fetched_at",
)


def parse_target(value):
    try:
        day, kind = value.split(":", 1)
        if date.fromisoformat(day).isoformat() != day or kind not in KINDS:
            raise ValueError
    except ValueError as error:
        raise argparse.ArgumentTypeError("target must be YYYY-MM-DD:industry or YYYY-MM-DD:concept") from error
    return day, kind


def minute_at(value, day):
    at = datetime.fromisoformat(value.replace("Z", "+00:00"))
    if at.tzinfo is None:
        raise ValueError(f"timezone missing in {value}")
    at = at.astimezone(SHANGHAI)
    if at.date().isoformat() != day or at.second or at.microsecond:
        raise ValueError(f"timestamp outside the minute grid: {value}")
    return at.strftime("%H:%M"), at


def _run_row(main, cold, run_id):
    for db in (cold, main):
        row = db.execute("""SELECT status,rank_type,snapshot_kind,requested_date,actual_trade_date,
            expected_total,fetched_total,snapshot_at FROM collection_run WHERE run_id=?""", (run_id,)).fetchone()
        if row:
            return row
    return None


def load_component(main, cold, day, kind):
    close_rows = main.execute("""SELECT market,code,money_available,snapshot_at
        FROM rank_snapshot WHERE trade_date=? AND snapshot_kind='daily_close' AND rank_type=?""",
        (day, kind)).fetchall()
    close_keys = {(row[0], row[1]) for row in close_rows}
    if not close_rows or len(close_keys) != len(close_rows):
        raise ValueError(f"{day} {kind}: daily-close rows are empty or duplicated")
    close_times = {minute_at(row[3], day)[0] for row in close_rows}
    if close_times != {"15:00"}:
        raise ValueError(f"{day} {kind}: daily-close timestamp is not exactly 15:00")

    observed_minutes = {}
    for (stamp,) in cold.execute("""SELECT DISTINCT snapshot_at FROM rank_intraday_work
        WHERE trade_date=? AND rank_type=?""", (day, kind)):
        clock, _ = minute_at(stamp, day)
        if clock in observed_minutes:
            raise ValueError(f"{day} {kind}: duplicate minute timestamp {clock}")
        observed_minutes[clock] = stamp
    missing_minutes = sorted(set(MINUTE_CLOCKS) - observed_minutes.keys())
    if missing_minutes:
        raise ValueError(f"{day} {kind}: missing minute timestamps {missing_minutes[:5]}")

    slots = {}
    provenance_missing = set()
    columns = ",".join(SOURCE_FIELDS)
    for clock in RESEARCH_CLOCKS:
        stamp = observed_minutes.get(clock)
        if not stamp:
            raise ValueError(f"{day} {kind}: missing five-minute boundary {clock}")
        rows = [dict(zip(SOURCE_FIELDS, row)) for row in cold.execute(
            f"SELECT {columns} FROM rank_intraday_work WHERE trade_date=? AND rank_type=? AND snapshot_at=?",
            (day, kind, stamp))]
        ids = {(row["market"], row["code"]) for row in rows}
        if not rows or len(ids) != len(rows):
            raise ValueError(f"{day} {kind} {clock}: empty or duplicated universe")
        if any(row["money_available"] != 1 for row in rows):
            raise ValueError(f"{day} {kind} {clock}: unavailable funding values")
        if any(row["market"] != 90 or not row["code"] for row in rows):
            raise ValueError(f"{day} {kind} {clock}: invalid market/code")
        run_ids = {row["run_id"] for row in rows}
        if len(run_ids) != 1:
            raise ValueError(f"{day} {kind} {clock}: mixed collection run IDs")
        run_id = next(iter(run_ids))
        run = _run_row(main, cold, run_id)
        if run is None:
            provenance_missing.add(clock)
        elif (run["status"] != "success" or run["rank_type"] != kind
              or run["snapshot_kind"] != "minute_work" or run["requested_date"] != day
              or run["actual_trade_date"] != day or run["expected_total"] != len(rows)
              or run["fetched_total"] != len(rows)
              or minute_at(run["snapshot_at"], day)[0] != clock):
            raise ValueError(f"{day} {kind} {clock}: collection run metadata conflicts with rows")
        slots[clock] = (stamp, rows, ids)

    close_ids = slots["15:00"][2]
    for clock in RESEARCH_CLOCKS:
        if slots[clock][2] != close_ids:
            raise ValueError(f"{day} {kind} {clock}: five-minute universe differs from 15:00")

    # The source covers an active subset. Publish only identities that also
    # exist in the daily-close universe; leave absent boards unavailable.
    matched = close_ids & close_keys
    if not matched:
        raise ValueError(f"{day} {kind}: no overlap with daily-close universe")
    return {
        "trade_date": day,
        "rank_type": kind,
        "minute_count": len(observed_minutes),
        "minute_clocks": set(observed_minutes),
        "source_codes": len(close_ids),
        "close_codes": len(close_keys),
        "matched_codes": len(matched),
        "unmatched_source_codes": len(close_ids - close_keys),
        "missing_close_codes": len(close_keys - matched),
        "close_rows": close_rows,
        "slots": slots,
        "matched": matched,
        "provenance_missing_slots": sorted(provenance_missing),
    }


def _timestamp_now():
    return datetime.now(UTC).isoformat(timespec="microseconds").replace("+00:00", "Z")


def refresh_manifest(db, day):
    close = db.execute("""SELECT
        coalesce(sum(rank_type='industry'),0),coalesce(sum(rank_type='concept'),0),
        coalesce(sum(rank_type='stock'),0),coalesce(sum(rank_type='stock' AND quote_available=1),0)
        FROM rank_snapshot WHERE trade_date=? AND snapshot_kind='daily_close'""", (day,)).fetchone()
    money = db.execute("""SELECT coalesce(sum(rank_type='industry'),0),coalesce(sum(rank_type='concept'),0)
        FROM board_money_5m WHERE trade_date=?""", (day,)).fetchone()
    stock_money, stock_kline = db.execute("""SELECT coalesce(sum(money_available),0),
        coalesce(sum(kline_available),0) FROM stock_research_5m WHERE trade_date=?""", (day,)).fetchone()
    expected = db.execute("""SELECT expected_stocks,expected_kline_stocks,expected_points
        FROM stock_archive_quality WHERE trade_date=?""", (day,)).fetchone()
    expected_stocks, expected_kline_stocks, expected_points = expected or (0, 0, 48)
    expected_kline_rows = expected_kline_stocks * expected_points

    rows = db.execute("""SELECT rank_type,market,code FROM rank_snapshot
        WHERE trade_date=? AND snapshot_kind='daily_close' ORDER BY rank_type,market,code""", (day,)).fetchall()
    digest = hashlib.sha256()
    for rank_type, market, code in rows:
        digest.update(f"{rank_type}|{market}|{code}\n".encode())
    code_hash = digest.hexdigest() if rows else ""
    sources = {source: count // 48 for source, count in db.execute(
        "SELECT source,sum(point_count) FROM stock_kline_source WHERE trade_date=? GROUP BY source ORDER BY source",
        (day,))}

    errors = []
    def validate(label, actual, expected_count):
        if actual != expected_count:
            errors.append(f"{label}: expected {expected_count}, got {actual}")
    if not close[0]:
        errors.append("industry daily close is missing")
    else:
        validate("industry money rows", money[0], close[0] * 48)
    if not close[1]:
        errors.append("concept daily close is missing")
    else:
        validate("concept money rows", money[1], close[1] * 48)
    if not expected_stocks:
        errors.append("stock archive quality is missing")
    else:
        validate("stock daily close rows", close[2], expected_stocks)
        validate("stock money rows", stock_money, expected_kline_stocks * 48)
    errors.sort()

    existing = db.execute("SELECT completed_at FROM daily_archive_manifest WHERE trade_date=?", (day,)).fetchone()
    completed_at = (existing[0] if existing and existing[0] else _timestamp_now()) if not errors else None
    updated_at = _timestamp_now()
    values = (day, "complete" if not errors else "incomplete", close[0], money[0], close[1], money[1],
              close[2], stock_money, stock_kline, close[3], expected_stocks, expected_kline_rows,
              len(rows), code_hash, json.dumps(sources, sort_keys=True), DARKTRADE_CONTRACT,
              DARKTRADETICK_CONTRACT, STOCK_KLINE_CONTRACT, PARSER_VERSION,
              json.dumps(errors, ensure_ascii=False), completed_at, updated_at)
    db.execute("""INSERT INTO daily_archive_manifest
        (trade_date,status,industry_close_rows,industry_money_rows,concept_close_rows,concept_money_rows,
         stock_close_rows,stock_money_rows,stock_kline_rows,stock_daily_kline_rows,expected_stock_rows,
         expected_stock_kline_rows,code_count,code_set_sha256,kline_source_counts_json,darktrade_contract,
         darktradetick_contract,stock_kline_contract,parser_version,validation_errors_json,completed_at,updated_at)
        VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
        ON CONFLICT(trade_date) DO UPDATE SET status=excluded.status,
         industry_close_rows=excluded.industry_close_rows,industry_money_rows=excluded.industry_money_rows,
         concept_close_rows=excluded.concept_close_rows,concept_money_rows=excluded.concept_money_rows,
         stock_close_rows=excluded.stock_close_rows,stock_money_rows=excluded.stock_money_rows,
         stock_kline_rows=excluded.stock_kline_rows,stock_daily_kline_rows=excluded.stock_daily_kline_rows,
         expected_stock_rows=excluded.expected_stock_rows,expected_stock_kline_rows=excluded.expected_stock_kline_rows,
         code_count=excluded.code_count,code_set_sha256=excluded.code_set_sha256,
         kline_source_counts_json=excluded.kline_source_counts_json,darktrade_contract=excluded.darktrade_contract,
         darktradetick_contract=excluded.darktradetick_contract,stock_kline_contract=excluded.stock_kline_contract,
         parser_version=excluded.parser_version,validation_errors_json=excluded.validation_errors_json,
         completed_at=excluded.completed_at,updated_at=excluded.updated_at""", values)
    return "complete" if not errors else "incomplete", errors, money


def write_day(db, day, plans):
    current = db.execute("SELECT revision_id FROM daily_archive_current WHERE trade_date=?", (day,)).fetchone()
    if current:
        raise ValueError(f"{day}: sealed revision exists; refusing to mutate it")
    for plan in plans:
        kind = plan["rank_type"]
        if db.execute("SELECT count(*) FROM board_money_5m WHERE trade_date=? AND rank_type=?",
                      (day, kind)).fetchone()[0]:
            raise ValueError(f"{day} {kind}: five-minute rows appeared after preflight")

    for plan in plans:
        kind, matched = plan["rank_type"], plan["matched"]
        records = []
        close_source = {}
        for clock in RESEARCH_CLOCKS:
            stamp, rows, _ = plan["slots"][clock]
            eligible = [row for row in rows if (row["market"], row["code"]) in matched]
            eligible.sort(key=lambda row: (-row["dark_money"], row["code"], row["market"]))
            for rank, row in enumerate(eligible, 1):
                local_clock, local_at = minute_at(row["snapshot_at"], plan["trade_date"])
                source_time = int(local_at.strftime("%y%m%d%H%M"))
                records.append((row["run_id"], row["snapshot_at"], plan["trade_date"], kind, rank,
                                row["market"], row["code"], row["name"], row["dark_money"],
                                row["regular_money"], row["main_money_inflow"], 1, source_time,
                                row["fetched_at"]))
                if clock == "15:00":
                    close_source[(row["market"], row["code"])] = row
        db.executemany("""INSERT INTO board_money_5m
            (run_id,snapshot_at,trade_date,rank_type,rank,market,code,name,dark_money,regular_money,
             main_money_inflow,money_available,source_time,fetched_at)
            VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)""", records)

        updated_close = 0
        for (market, code), row in close_source.items():
            cursor = db.execute("""UPDATE rank_snapshot SET money_available=1,dark_money=?,regular_money=?,
                main_money_inflow=?,dark_activity=?,dark_inflow_ratio=?,up_count=?,flat_count=?,down_count=?,
                leader_name=?,leader_code=? WHERE trade_date=? AND snapshot_kind='daily_close'
                AND rank_type=? AND market=? AND code=? AND money_available=0""",
                (row["dark_money"], row["regular_money"], row["main_money_inflow"], row["dark_activity"],
                 row["dark_inflow_ratio"], row["up_count"], row["flat_count"], row["down_count"],
                 row["leader_name"], row["leader_code"], plan["trade_date"], kind, market, code))
            updated_close += cursor.rowcount

        expected_research = len(RESEARCH_CLOCKS)
        expected_minutes = plan["minute_count"]
        missing_minutes = sorted(set(MINUTE_CLOCKS) - plan["minute_clocks"])
        missing_research = []
        missing_close = [] if plan["close_rows"] else ["15:00"]
        compacted_at = _timestamp_now()
        db.execute("""INSERT INTO research_quality
            (trade_date,rank_type,expected_minutes,collected_minutes,expected_research,collected_research,
             expected_daily_close,collected_daily_close,missing_minutes_json,missing_research_json,
             missing_daily_close_json,compacted_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
            ON CONFLICT(trade_date,rank_type) DO UPDATE SET expected_minutes=excluded.expected_minutes,
             collected_minutes=excluded.collected_minutes,expected_research=excluded.expected_research,
             collected_research=excluded.collected_research,expected_daily_close=excluded.expected_daily_close,
             collected_daily_close=excluded.collected_daily_close,missing_minutes_json=excluded.missing_minutes_json,
             missing_research_json=excluded.missing_research_json,missing_daily_close_json=excluded.missing_daily_close_json,
             compacted_at=excluded.compacted_at""",
            (day, kind, 240, expected_minutes, 48, expected_research, 1, 1 if plan["close_rows"] else 0,
             json.dumps(missing_minutes), json.dumps(missing_research), json.dumps(missing_close), compacted_at))
        plan["written_funding_rows"] = len(records)
        plan["updated_close_funding_rows"] = updated_close
    return refresh_manifest(db, day)


def run(args):
    main_path, cold_path = distinct_paths(args.database, args.cold_database)
    targets = list(dict.fromkeys(args.target))
    if not targets:
        raise ValueError("at least one --target is required")
    plans = []
    with closing(read_only(main_path)) as main, closing(read_only(cold_path)) as cold:
        main.row_factory = sqlite3.Row
        cold.row_factory = sqlite3.Row
        for day, kind in targets:
            plans.append(load_component(main, cold, day, kind))
        for plan in plans:
            if main.execute("SELECT revision_id FROM daily_archive_current WHERE trade_date=?",
                            (plan["trade_date"],)).fetchone():
                raise ValueError(f"{plan['trade_date']}: sealed revision exists")
            if main.execute("SELECT count(*) FROM board_money_5m WHERE trade_date=? AND rank_type=?",
                            (plan["trade_date"], plan["rank_type"])).fetchone()[0]:
                raise ValueError(f"{plan['trade_date']} {plan['rank_type']}: existing five-minute rows require review")
    report = []
    for plan in plans:
        report.append({k: plan[k] for k in ("trade_date", "rank_type", "minute_count", "source_codes",
                       "close_codes", "matched_codes", "unmatched_source_codes", "missing_close_codes",
                       "provenance_missing_slots")})
    if not args.apply:
        return {"status": "dry_run", "targets": report}

    by_day = {}
    for plan in plans:
        by_day.setdefault(plan["trade_date"], []).append(plan)
    results = []
    with storage_lock(main_path, timeout=120), closing(sqlite3.connect(main_path, timeout=30)) as db:
        db.execute("PRAGMA busy_timeout=30000")
        db.execute("PRAGMA synchronous=FULL")
        for day, day_plans in sorted(by_day.items()):
            db.execute("BEGIN IMMEDIATE")
            try:
                manifest_status, errors, money_counts = write_day(db, day, day_plans)
                db.commit()
            except BaseException:
                db.rollback()
                raise
            results.append({"trade_date": day, "manifest_status": manifest_status,
                            "validation_errors": errors, "industry_money_rows": money_counts[0],
                            "concept_money_rows": money_counts[1]})
    for plan in plans:
        report_entry = next(x for x in report if x["trade_date"] == plan["trade_date"] and x["rank_type"] == plan["rank_type"])
        report_entry["written_funding_rows"] = plan["written_funding_rows"]
        report_entry["updated_close_funding_rows"] = plan["updated_close_funding_rows"]
    return {"status": "applied", "targets": report, "dates": results}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--database", type=Path, required=True)
    parser.add_argument("--cold-database", type=Path, required=True)
    parser.add_argument("--target", type=parse_target, action="append", default=[])
    parser.add_argument("--apply", action="store_true", help="commit the targeted recovery")
    args = parser.parse_args()
    try:
        print(json.dumps(run(args), ensure_ascii=False, indent=2))
    except (OSError, ValueError, sqlite3.Error) as error:
        parser.exit(1, f"recovery failed: {error}\n")


if __name__ == "__main__":
    main()
