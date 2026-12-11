#!/usr/bin/env python3
"""Export ShadowFlow daily research datasets from SQLite."""

from __future__ import annotations

import argparse
from contextlib import closing, contextmanager
import csv
from datetime import date
import json
import os
import shutil
import sqlite3
import sys
import tempfile
from pathlib import Path
from typing import Any, Iterable


DATASETS = {
    "revisions": (
        "daily_archive_revision",
        """
        SELECT revision.*
        FROM export_revisions AS current
        JOIN daily_archive_revision AS revision ON revision.revision_id=current.revision_id
        WHERE current.trade_date BETWEEN ? AND ?
        ORDER BY revision.trade_date,revision.revision_no
        """,
    ),
    "daily_close": (
        "rank_snapshot",
        """
        SELECT snapshot.*
        FROM rank_snapshot AS snapshot
        JOIN export_revisions AS current ON current.trade_date=snapshot.trade_date
        WHERE current.trade_date BETWEEN ? AND ? AND snapshot.snapshot_kind='daily_close'
        ORDER BY snapshot.trade_date,
          CASE snapshot.rank_type WHEN 'industry' THEN 1 WHEN 'concept' THEN 2 ELSE 3 END,
          snapshot.rank
        """,
    ),
    "daily_features": (
        "daily_feature",
        """
        SELECT feature.*
        FROM export_revisions AS current
        JOIN daily_feature AS feature ON feature.revision_id=current.revision_id
        WHERE current.trade_date BETWEEN ? AND ?
        ORDER BY feature.trade_date,feature.rank_type,feature.code
        """,
    ),
    "daily_feature_sets": (
        "daily_feature_set",
        """
        SELECT features.* FROM export_revisions AS current
        JOIN daily_feature_set AS features ON features.revision_id=current.revision_id
        WHERE current.trade_date BETWEEN ? AND ? ORDER BY current.trade_date
        """,
    ),
    "future_labels": (
        "future_return_label",
        """
        SELECT label.*
        FROM export_revisions AS current
        JOIN future_return_label AS label ON label.signal_revision_id=current.revision_id
          AND label.signal_date=current.trade_date
        LEFT JOIN export_revisions AS target_current
          ON target_current.trade_date=label.target_date
         AND target_current.revision_id=label.target_revision_id
        WHERE current.trade_date BETWEEN ? AND ?
          AND target_current.trade_date IS NOT NULL
        ORDER BY label.signal_date,label.horizon,label.rank_type,label.code,label.target_revision_id
        """,
    ),
    "future_label_history": (
        "future_return_label",
        """
        SELECT label.*
        FROM export_revisions AS current
        JOIN future_return_label AS label ON label.signal_revision_id=current.revision_id
          AND label.signal_date=current.trade_date
        LEFT JOIN export_revisions AS target_current
          ON target_current.trade_date=label.target_date
         AND target_current.revision_id=label.target_revision_id
        WHERE current.trade_date BETWEEN ? AND ?
          AND target_current.trade_date IS NOT NULL
        ORDER BY label.signal_date,label.horizon,label.rank_type,label.code,label.target_revision_id
        """,
    ),
    "future_labels_diagnostic_unsealed": (
        "future_return_label",
        """
        SELECT label.*
        FROM export_revisions AS current
        JOIN future_return_label AS label ON label.signal_revision_id=current.revision_id
          AND label.signal_date=current.trade_date
        WHERE current.trade_date BETWEEN ? AND ?
          AND label.target_revision_id=''
          AND label.label_status='unqualified_raw_close_unsealed_target'
        ORDER BY label.signal_date,label.horizon,label.rank_type,label.code
        """,
    ),
    "board_money_5m": (
        "board_money_5m",
        """
        SELECT money.*
        FROM board_money_5m AS money
        JOIN export_revisions AS current ON current.trade_date=money.trade_date
        WHERE current.trade_date BETWEEN ? AND ?
        ORDER BY money.trade_date,money.rank_type,money.code,money.snapshot_at
        """,
    ),
    "stock_research_5m": (
        "stock_research_5m",
        """
        SELECT research.*
        FROM stock_research_5m AS research
        JOIN export_revisions AS current ON current.trade_date=research.trade_date
        WHERE current.trade_date BETWEEN ? AND ?
        ORDER BY research.trade_date,research.market,research.code,research.minute_index
        """,
    ),
}


def iso_date(value: str) -> str:
    try:
        parsed = date.fromisoformat(value)
    except ValueError as error:
        raise argparse.ArgumentTypeError("dates must use YYYY-MM-DD") from error
    if parsed.isoformat() != value:
        raise argparse.ArgumentTypeError("dates must use YYYY-MM-DD")
    return value


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--database", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--from-date", required=True, type=iso_date)
    parser.add_argument("--to-date", required=True, type=iso_date)
    parser.add_argument("--format", choices=("csv", "parquet", "both"), default="parquet")
    parser.add_argument("--batch-size", type=int, default=20_000)
    parser.add_argument("--include-unqualified-labels", action="store_true",
                        help="include diagnostic unadjusted price changes; these are not investment-return labels")
    return parser.parse_args()


def open_read_only(path: Path) -> sqlite3.Connection:
    if not path.is_file():
        raise SystemExit(f"database not found: {path}")
    connection = sqlite3.connect(
        path.resolve().as_uri() + "?mode=ro",
        uri=True,
        isolation_level=None,
    )
    connection.row_factory = sqlite3.Row
    return connection


@contextmanager
def frozen_database(path: Path):
    # Hold a repeatable-read snapshot directly on the read-only connection with
    # an in-memory TEMP table instead of copying multi-GiB raw tables to /tmp.
    with closing(open_read_only(path)) as connection:
        connection.execute("PRAGMA temp_store=MEMORY")
        connection.execute("BEGIN")
        try:
            connection.execute("SELECT count(*) FROM sqlite_master").fetchone()
            prepare_export_revisions(connection)
            connection.execute("PRAGMA query_only=ON")
            yield connection
        finally:
            if connection.in_transaction:
                connection.execute("ROLLBACK")


def prepare_export_revisions(connection: sqlite3.Connection) -> None:
    connection.execute("""CREATE TEMP TABLE export_revisions (
        trade_date TEXT PRIMARY KEY, revision_id TEXT UNIQUE, revision_no INTEGER,
        content_sha256 TEXT, created_at TEXT)""")
    candidates = {}
    for row in connection.execute("""
        SELECT revision.revision_id,current.trade_date,revision.revision_no,
               revision.content_sha256,revision.created_at,revision.manifest_json,manifest.updated_at
        FROM daily_archive_current AS current
        JOIN daily_archive_revision AS revision
          ON revision.revision_id=current.revision_id AND revision.trade_date=current.trade_date
        JOIN daily_archive_manifest AS manifest ON manifest.trade_date=current.trade_date
        WHERE manifest.status='complete' ORDER BY current.trade_date
    """):
        saved = json.loads(row["manifest_json"])
        if (not isinstance(saved, dict) or saved.get("status") != "complete"
                or saved.get("trade_date") != row["trade_date"]
                or saved.get("updated_at") != row["updated_at"] or not row["content_sha256"]):
            continue
        candidates[row["revision_id"]] = tuple(row[column] for column in (
            "trade_date", "revision_id", "revision_no", "content_sha256", "created_at"))

    current = dict(connection.execute("SELECT trade_date,revision_id FROM daily_archive_current"))
    feature_columns = {row[1] for row in connection.execute("PRAGMA table_info(daily_feature_set)")}
    if not {"feature_version", "calendar_window_json"}.issubset(feature_columns):
        # Older generators used archive counts as trading-day offsets. A
        # missing calendar proof cannot be reconstructed from weekdays here.
        return
    # A later day's rolling features can depend on a currently unsealed
    # correction. Do not publish those stale derived rows as a complete day.
    for row in connection.execute("""SELECT revision_id,trade_date,feature_version,
            source_revisions_json,calendar_window_json FROM daily_feature_set"""):
        candidate = candidates.get(row["revision_id"])
        if (candidate is None or candidate[0] != row["trade_date"]
                or row["feature_version"] != "daily-features-v2"):
            continue
        sources = json.loads(row["source_revisions_json"])
        calendar_window = json.loads(row["calendar_window_json"])
        if not isinstance(sources, list) or not sources:
            continue
        if (not isinstance(calendar_window, list) or not 1 <= len(calendar_window) <= 60
                or not all(isinstance(day, str) for day in calendar_window)
                or calendar_window != sorted(set(calendar_window), reverse=True)
                or calendar_window[0] != row["trade_date"]):
            continue
        try:
            if any(date.fromisoformat(day).isoformat() != day for day in calendar_window):
                continue
        except ValueError:
            continue
        source_dates = [source.get("trade_date") if isinstance(source, dict) else None
                        for source in sources]
        # Use the exact exchange-calendar window persisted by the generator.
        # Holidays are not inferred from weekdays. Stop at the first missing
        # revision; a later backfill which extends the chain requires rebuilt
        # features instead of silently accepting an obsolete shorter window.
        expected_dates = []
        for day in calendar_window:
            if day not in current:
                break
            expected_dates.append(day)
        if not 1 <= len(sources) <= 60 or source_dates != expected_dates:
            continue
        valid = True
        for source in sources:
            known = candidates.get(source.get("revision_id")) if isinstance(source, dict) else None
            if known is None or known[0] != source.get("trade_date") or known[3] != source.get("content_sha256"):
                valid = False
                break
        if valid:
            connection.execute("INSERT INTO export_revisions VALUES (?,?,?,?,?)", candidate)


def table_schema(connection: sqlite3.Connection, table: str):
    try:
        import pyarrow as pa
    except ImportError as error:
        raise SystemExit("Parquet export requires pyarrow: python3 -m pip install pyarrow") from error
    fields = []
    for row in connection.execute(f"PRAGMA table_info({table})"):
        declared = str(row["type"]).upper()
        if "INT" in declared:
            arrow_type = pa.int64()
        elif "REAL" in declared or "FLOA" in declared or "DOUB" in declared:
            arrow_type = pa.float64()
        elif "BLOB" in declared:
            arrow_type = pa.binary()
        else:
            arrow_type = pa.string()
        fields.append(pa.field(row["name"], arrow_type, nullable=not bool(row["notnull"])))
    return pa.schema(fields)


def label_qualification_predicate(connection: sqlite3.Connection, include_unqualified: bool) -> str:
    if include_unqualified:
        return "1=1"
    columns = {row["name"] for row in connection.execute("PRAGMA table_info(future_return_label)")}
    # An old database without qualification metadata has no certified labels.
    return "label.label_status='qualified'" if "label_status" in columns else "0=1"


def batches(cursor: sqlite3.Cursor, batch_size: int) -> Iterable[list[sqlite3.Row]]:
    while True:
        batch = cursor.fetchmany(batch_size)
        if not batch:
            return
        yield batch


def export_csv(
    connection: sqlite3.Connection,
    query: str,
    parameters: tuple[str, str],
    output: Path,
    batch_size: int,
) -> int:
    cursor = connection.execute(query, parameters)
    columns = [item[0] for item in cursor.description]
    count = 0
    with output.open("w", encoding="utf-8-sig", newline="") as handle:
        writer = csv.writer(handle)
        writer.writerow(columns)
        for batch in batches(cursor, batch_size):
            writer.writerows(tuple(row[column] for column in columns) for row in batch)
            count += len(batch)
    return count


def export_parquet(
    connection: sqlite3.Connection,
    table: str,
    query: str,
    parameters: tuple[str, str],
    output: Path,
    batch_size: int,
) -> int:
    try:
        import pyarrow as pa
        import pyarrow.parquet as pq
    except ImportError as error:
        raise SystemExit("Parquet export requires pyarrow: python3 -m pip install pyarrow") from error
    schema = table_schema(connection, table)
    cursor = connection.execute(query, parameters)
    desc_index = {item[0]: idx for idx, item in enumerate(cursor.description)}
    col_indices = [desc_index[name] for name in schema.names]
    count = 0
    writer = pq.ParquetWriter(output, schema=schema, compression="zstd")
    try:
        for batch in batches(cursor, batch_size):
            columns = list(zip(*batch))
            arrays = [
                pa.array(columns[col_idx], type=field.type)
                for col_idx, field in zip(col_indices, schema)
            ]
            writer.write_table(pa.Table.from_arrays(arrays, schema=schema))
            count += len(batch)
    finally:
        writer.close()
    return count


def selected_revisions(connection: sqlite3.Connection, start: str, end: str) -> list[dict[str, Any]]:
    rows = connection.execute(
        """
        SELECT revision.revision_id,revision.trade_date,revision.revision_no,
               revision.content_sha256,revision.created_at
        FROM export_revisions AS current
        JOIN daily_archive_revision AS revision ON revision.revision_id=current.revision_id
        WHERE current.trade_date BETWEEN ? AND ?
        ORDER BY current.trade_date
        """,
        (start, end),
    )
    return [dict(row) for row in rows]


def export_bundle(args: argparse.Namespace) -> None:
    if args.from_date > args.to_date:
        raise SystemExit("--from-date must not be after --to-date")
    if args.batch_size < 1:
        raise SystemExit("--batch-size must be positive")
    args.output.parent.mkdir(parents=True, exist_ok=True)
    if args.output.exists() and (not args.output.is_dir() or any(args.output.iterdir())):
        raise SystemExit("output must be a new or empty directory; existing exports are not overwritten")
    with frozen_database(args.database) as connection, tempfile.TemporaryDirectory(
        prefix=".shadowflow-export-", dir=args.output.parent
    ) as directory:
        staging = Path(directory)
        revisions = selected_revisions(connection, args.from_date, args.to_date)
        if not revisions:
            raise SystemExit("no current complete archive revisions in the requested range")
        manifest: dict[str, Any] = {
            "database": str(args.database.resolve()),
            "from_date": args.from_date,
            "to_date": args.to_date,
            "revisions": revisions,
            "datasets": {},
            "snapshot": "sqlite-readonly-repeatable-read",
            "scope": "current-complete-sealed-archives",
            "future_label_history_scope": "alias-of-current-future-labels",
            "feature_calendar_evidence": "daily_feature_set.calendar_window_json",
            "labels": {
                "include_unqualified": bool(getattr(args, "include_unqualified_labels", False)),
                "corporate_actions_available": False,
                "training_ready": False,
                "diagnostic_return_basis": "unadjusted_close_price_change",
                "diagnostic_extrema_basis": "daily_closes_only",
            },
        }
        qualification = label_qualification_predicate(
            connection, bool(getattr(args, "include_unqualified_labels", False)))
        manifest["label_target_revisions"] = [dict(row) for row in connection.execute("""
            SELECT DISTINCT target.* FROM export_revisions AS signal
            JOIN future_return_label AS label ON label.signal_revision_id=signal.revision_id
              AND label.signal_date=signal.trade_date
            JOIN export_revisions AS target ON target.revision_id=label.target_revision_id
              AND target.trade_date=label.target_date
            WHERE signal.trade_date BETWEEN ? AND ? AND """ + qualification + """ ORDER BY target.trade_date
        """, (args.from_date, args.to_date))]
        selected_dates = {item["trade_date"] for item in revisions}
        present_dates = {row[0] for row in connection.execute("""
            SELECT trade_date FROM rank_snapshot WHERE snapshot_kind='daily_close' AND trade_date BETWEEN ? AND ?
            UNION SELECT trade_date FROM daily_archive_current WHERE trade_date BETWEEN ? AND ?
        """, (args.from_date, args.to_date, args.from_date, args.to_date))}
        manifest["excluded_dates"] = sorted(present_dates - selected_dates)
        parameters = (args.from_date, args.to_date)
        datasets = dict(DATASETS)
        if connection.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='stock_kline_quality'").fetchone():
            datasets["stock_kline_quality"] = ("stock_kline_quality", """
                SELECT quality.* FROM stock_kline_quality AS quality
                JOIN export_revisions AS current ON current.trade_date=quality.trade_date
                WHERE current.trade_date BETWEEN ? AND ? ORDER BY quality.trade_date,quality.market,quality.code
            """)
        if (getattr(args, "include_unqualified_labels", False)
                and connection.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='future_return_label_legacy'").fetchone()):
            datasets["future_labels_legacy"] = ("future_return_label_legacy", """
                SELECT * FROM future_return_label_legacy
                WHERE signal_date BETWEEN ? AND ?
                ORDER BY signal_date,horizon,rank_type,code,target_revision_id,label_version
            """)
            manifest["labels"]["legacy_scope"] = "quarantined-historical-evidence-no-current-raw-materialization-guarantee"
        for name, (table, query) in datasets.items():
            if name == "future_label_history" and "future_labels" in manifest["datasets"]:
                if args.format in ("csv", "both"):
                    shutil.copyfile(staging / "future_labels.csv", staging / "future_label_history.csv")
                if args.format in ("parquet", "both"):
                    shutil.copyfile(staging / "future_labels.parquet", staging / "future_label_history.parquet")
                manifest["datasets"][name] = dict(manifest["datasets"]["future_labels"])
                continue
            if name in ("future_labels", "future_label_history"):
                query = query.replace("WHERE current.trade_date BETWEEN ? AND ?",
                                      "WHERE current.trade_date BETWEEN ? AND ? AND " + qualification)
            if (name == "future_labels_diagnostic_unsealed"
                    and not getattr(args, "include_unqualified_labels", False)):
                continue
            counts = []
            if args.format in ("csv", "both"):
                path = staging / f"{name}.csv"
                counts.append(export_csv(connection, query, parameters, path, args.batch_size))
            if args.format in ("parquet", "both"):
                path = staging / f"{name}.parquet"
                counts.append(export_parquet(connection, table, query, parameters, path, args.batch_size))
            if len(set(counts)) > 1:
                raise RuntimeError(f"CSV/Parquet row counts differ for {name}")
            manifest["datasets"][name] = {"rows": counts[0]}
        (staging / "manifest.json").write_text(
            json.dumps(manifest, ensure_ascii=False, indent=2) + "\n",
            encoding="utf-8",
        )
        # Publish the package only after every dataset succeeds. Replacing a
        # non-empty directory fails, including a competing export's output.
        os.replace(staging, args.output)


def main() -> int:
    export_bundle(parse_args())
    return 0


if __name__ == "__main__":
    sys.exit(main())
