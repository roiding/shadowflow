package sqlite

import (
	"fmt"
	"time"
)

// migrateAnalyticsCalendarWindow adds the persisted evidence exporter uses to
// verify that a feature row did not bridge a missing exchange trading day. It
// deliberately leaves existing rows with an empty window so callers can
// distinguish legacy metadata from a validated calendar snapshot.
func migrateAnalyticsCalendarWindow(store *Store) error {
	done, err := store.migrationPending("analytics_calendar_window_v1")
	if err != nil {
		return err
	}
	if !done {
		return nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRow(`SELECT EXISTS(
SELECT 1 FROM pragma_table_info('daily_feature_set')
WHERE name='calendar_window_json')`).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		if _, err := tx.Exec(`ALTER TABLE daily_feature_set
ADD COLUMN calendar_window_json TEXT NOT NULL DEFAULT '[]'`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at)
VALUES ('analytics_calendar_window_v1',?)`, formatTimestamp(time.Now())); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit analytics calendar window migration: %w", err)
	}
	return nil
}

// migrateAnalyticsLabelSemantics retains every pre-fix label as evidence but
// quarantines it under legacy_unqualified. Those rows used unadjusted closes
// (F01) and possibly skipped missing archive days (F02), so they remain in
// storage for diagnosis while normal reads and exports exclude them.
func migrateAnalyticsLabelSemantics(store *Store) error {
	done, err := store.migrationPending("analytics_label_semantics_v2")
	if err != nil {
		return err
	}
	if !done {
		return nil
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	columns := map[string]bool{}
	rows, err := tx.Query(`SELECT name FROM pragma_table_info('future_return_label')`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	statusColumnExisted := columns["label_status"]
	var oldRows int
	if err := tx.QueryRow(`SELECT count(*) FROM future_return_label
WHERE label_version<>?`, futureLabelVersion).Scan(&oldRows); err != nil {
		return err
	}
	if !statusColumnExisted {
		if _, err := tx.Exec(`ALTER TABLE future_return_label
ADD COLUMN label_status TEXT NOT NULL DEFAULT 'legacy_unqualified'`); err != nil {
			return err
		}
		// ALTER TABLE cannot add a custom value to an existing column. The
		// constant default therefore stays legacy_unqualified for old rows,
		// while analytics INSERTs always provide the status explicitly.
	}
	if !columns["path_close_days"] {
		if _, err := tx.Exec(`ALTER TABLE future_return_label
ADD COLUMN path_close_days INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS future_return_label_legacy (
signal_revision_id TEXT NOT NULL,
target_revision_id TEXT NOT NULL,
signal_date TEXT NOT NULL,
target_date TEXT NOT NULL,
horizon INTEGER NOT NULL,
rank_type TEXT NOT NULL,
market INTEGER NOT NULL,
code TEXT NOT NULL,
return_rate REAL NOT NULL,
relative_industry_return REAL,
max_favorable_return REAL NOT NULL,
max_adverse_return REAL NOT NULL,
label_version TEXT NOT NULL,
generated_at TEXT NOT NULL,
label_status TEXT NOT NULL DEFAULT 'legacy_unqualified',
path_close_days INTEGER NOT NULL DEFAULT 0,
PRIMARY KEY (signal_revision_id,target_revision_id,horizon,rank_type,market,code,label_version)
)`); err != nil {
		return err
	}
	// A missing status column means every row predates the contract. If an
	// interrupted implementation already added it, quarantine only rows with
	// an older label version. Evidence lives only in the independent table so
	// a later rebuild cannot overwrite it through the primary-key upsert.
	if oldRows > 0 {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO future_return_label_legacy
SELECT signal_revision_id,target_revision_id,signal_date,target_date,horizon,rank_type,market,code,
return_rate,relative_industry_return,max_favorable_return,max_adverse_return,label_version,generated_at,
'legacy_unqualified',path_close_days
FROM future_return_label WHERE label_version<>?`, futureLabelVersion); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE future_return_label
SET label_status='legacy_unqualified'
WHERE label_version<>?`, futureLabelVersion); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM future_return_label
WHERE label_version<>?`, futureLabelVersion); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO database_maintenance(name,completed_at)
VALUES ('analytics_label_semantics_v2',?)`, formatTimestamp(time.Now())); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit analytics label semantics migration: %w", err)
	}
	return nil
}
