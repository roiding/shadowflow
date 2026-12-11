#!/usr/bin/env python3
"""Remove board minute work only after that board type's 5m/end-of-day archive is complete."""

import argparse
from contextlib import closing
from datetime import date, datetime, timedelta, timezone
import json
import os
from pathlib import Path
import sqlite3

from storage_common import distinct_paths, read_only, shanghai_day_utc_bounds, storage_lock


ZONE = timezone(timedelta(hours=8))
KINDS = ("industry", "concept")
CLOCKS = {f"{minute // 60:02d}:{minute % 60:02d}"
          for start, end in ((575, 690), (785, 900)) for minute in range(start, end + 1, 5)}


def board_archive_complete(main, day, kind):
    if kind not in KINDS:
        raise ValueError("invalid board type")
    quality = main.execute("""SELECT expected_research,collected_research,expected_daily_close,collected_daily_close,
      missing_research_json,missing_daily_close_json FROM research_quality WHERE trade_date=? AND rank_type=?""",
                           (day, kind)).fetchone()
    if (not quality or tuple(quality[:4]) != (48, 48, 1, 1)
            or json.loads(quality[4])
            or (quality[5] not in (None, "", "[]", "null") and json.loads(quality[5]))):
        return False
    closes = main.execute("""SELECT market,code,money_available FROM rank_snapshot
      WHERE trade_date=? AND snapshot_kind='daily_close' AND rank_type=?""", (day, kind)).fetchall()
    keys = {(row[0], row[1]) for row in closes}
    if not closes or len(keys) != len(closes) or any(row[2] != 1 for row in closes):
        return False
    observed = {}
    for market, code, snapshot_at, available in main.execute("""SELECT market,code,snapshot_at,money_available
      FROM board_money_5m WHERE trade_date=? AND rank_type=? ORDER BY market,code,snapshot_at""", (day, kind)):
        if (market, code) not in keys or available != 1:
            return False
        try:
            at = datetime.fromisoformat(snapshot_at.replace("Z", "+00:00"))
            if at.tzinfo is None:
                return False
            at = at.astimezone(ZONE)
        except ValueError:
            return False
        if at.date().isoformat() != day or at.second or at.microsecond or at.strftime("%H:%M") not in CLOCKS:
            return False
        slots = observed.setdefault((market, code), set())
        clock = at.strftime("%H:%M")
        if clock in slots:
            return False
        slots.add(clock)
    return set(observed) == keys and all(slots == CLOCKS for slots in observed.values())


def counts(db, day, kind):
    start_utc, end_utc = shanghai_day_utc_bounds(day)
    return {"work_rows": db.execute("SELECT count(*) FROM rank_intraday_work WHERE trade_date=? AND rank_type=?", (day, kind)).fetchone()[0],
            "raw_rows": db.execute("""SELECT count(*) FROM raw_response WHERE snapshot_kind='research_5m'
              AND snapshot_at>=? AND snapshot_at<? AND rank_type=?""", (start_utc, end_utc, kind)).fetchone()[0]}


def candidate_dates(main, cold, before):
    before_start_utc, _ = shanghai_day_utc_bounds(before)
    days = set()
    for db in (main, cold):
        if db is None:
            continue
        days.update(row[0] for row in db.execute("SELECT DISTINCT trade_date FROM rank_intraday_work WHERE trade_date<?", (before,)))
        days.update(row[0] for row in db.execute("""SELECT DISTINCT date(snapshot_at,'+8 hours') FROM raw_response
          WHERE snapshot_kind='research_5m' AND snapshot_at<? AND rank_type IN ('industry','concept')""", (before_start_utc,)))
    return sorted(days)


def remove_rows(db, day, kind):
    start_utc, end_utc = shanghai_day_utc_bounds(day)
    work = db.execute("DELETE FROM rank_intraday_work WHERE trade_date=? AND rank_type=?", (day, kind)).rowcount
    raw = db.execute("""DELETE FROM raw_response WHERE snapshot_kind='research_5m'
      AND snapshot_at>=? AND snapshot_at<? AND rank_type=?""", (start_utc, end_utc, kind)).rowcount
    return {"work_rows": work, "raw_rows": raw}


def prune(main_path, cold_path, before, *, apply=False):
    if date.fromisoformat(before).isoformat() != before or before > datetime.now(ZONE).date().isoformat():
        raise ValueError("before must be a non-future YYYY-MM-DD")
    if cold_path:
        main_path, cold_path = distinct_paths(main_path, cold_path)
    else:
        main_path = Path(main_path).resolve(strict=True)
    if not main_path.is_file() or cold_path and not cold_path.is_file():
        raise ValueError("main/cold databases must already exist")
    result = {"status": "complete" if apply else "dry_run", "before_date": before,
              "deleted_work_rows": 0, "deleted_raw_rows": 0, "parts": [], "retained_parts": []}
    with storage_lock(main_path, timeout=120), closing(sqlite3.connect(main_path, timeout=10) if apply else read_only(main_path)) as main:
        if Path(str(main_path) + ".restore-in-progress").exists():
            raise ValueError("paired restore is incomplete")
        cold = sqlite3.connect(cold_path, timeout=10) if apply and cold_path else read_only(cold_path) if cold_path else None
        try:
            main.execute("PRAGMA cache_size=-8192")
            if cold:
                cold.execute("PRAGMA cache_size=-8192")
                if apply:
                    cold.execute("PRAGMA synchronous=FULL")
            for day in candidate_dates(main, cold, before):
                for kind in KINDS:
                    available = {"main": counts(main, day, kind), "cold": counts(cold, day, kind) if cold else {"work_rows": 0, "raw_rows": 0}}
                    if not any(value for count in available.values() for value in count.values()):
                        continue
                    if not board_archive_complete(main, day, kind):
                        result["retained_parts"].append({"trade_date": day, "rank_type": kind, **available})
                        continue
                    part = {"trade_date": day, "rank_type": kind, **available}
                    if apply:
                        main.execute("BEGIN IMMEDIATE")
                        try:
                            if not board_archive_complete(main, day, kind):
                                raise ValueError("board archive changed before pruning")
                            if cold:
                                cold.execute("BEGIN IMMEDIATE")
                                part["cold"] = remove_rows(cold, day, kind)
                                # The long-term source stays locked in main.
                                # A crash between commits can only leave some
                                # redundant minute rows for the next run.
                                cold.commit()
                            part["main"] = remove_rows(main, day, kind)
                            main.commit()
                        except BaseException:
                            main.rollback()
                            if cold:
                                cold.rollback()
                            raise
                    result["parts"].append(part)
                    for count in (part["main"], part["cold"]):
                        result["deleted_work_rows"] += count["work_rows"]
                        result["deleted_raw_rows"] += count["raw_rows"]
                    if apply:
                        print(json.dumps({"pruned": part}, ensure_ascii=False), flush=True)
                if apply and cold and cold.execute("SELECT 1 FROM sqlite_schema WHERE name='cold_archive_day'").fetchone():
                    day_start_utc, day_end_utc = shanghai_day_utc_bounds(day)
                    if (cold.execute("SELECT count(*) FROM rank_intraday_work WHERE trade_date=?", (day,)).fetchone()[0] == 0
                            and cold.execute("SELECT count(*) FROM raw_response WHERE snapshot_kind='research_5m' AND snapshot_at>=? AND snapshot_at<?", (day_start_utc, day_end_utc)).fetchone()[0] == 0):
                        cold.execute("DELETE FROM cold_archive_day WHERE trade_date=?", (day,))
                        cold.commit()
            if apply:
                main.execute("PRAGMA wal_checkpoint(TRUNCATE)")
        finally:
            if cold:
                cold.close()
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--database", type=Path, required=True)
    parser.add_argument("--cold-database", type=Path)
    parser.add_argument("--before", default=datetime.now(ZONE).date().isoformat())
    parser.add_argument("--apply", action="store_true")
    args = parser.parse_args()
    os.umask(0o077)
    if hasattr(os, "nice"):
        os.nice(10)
    print(json.dumps(prune(args.database, args.cold_database, args.before, apply=args.apply), ensure_ascii=False), flush=True)


if __name__ == "__main__":
    main()
