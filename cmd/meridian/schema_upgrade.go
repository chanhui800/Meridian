package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The updater that performs a takeover is the OLD release. Use its existing
// restore journal: it is consumed before openDB checks the schema, even when
// the previous installer or Docker helper only rolls back the executable.
const schemaTrialPrefix = "meridian schema trial "

func schemaTrialVersion(path string) (int, error) {
	// #nosec G304 G703 -- path is the administrator-configured local DB_PATH; suffix is a constant marker filename.
	data, err := os.ReadFile(path + backupAppliedSuffix)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	value, trial := strings.CutPrefix(strings.TrimSpace(string(data)), schemaTrialPrefix)
	if !trial {
		return 0, nil
	}
	version, err := strconv.Atoi(value)
	if err != nil || version < 1 {
		return 0, errors.New("invalid schema trial marker")
	}
	return version, nil
}

func prepareControllerDatabase(path string) (*restoreAppliedState, bool, error) {
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil, false, nil
	}
	trial, err := schemaTrialVersion(path)
	if err != nil {
		return nil, false, err
	}
	if trial == databaseSchemaVersion {
		// A restart of the candidate must not discard new writes. Only a
		// rollback to an older executable consumes the migration snapshot.
		// #nosec G703 -- path is the administrator-configured local DB_PATH with fixed rollback constants.
		if _, err := os.Stat(filepath.Join(path+backupRollbackSuffix, backupDatabaseEntry)); err != nil {
			return nil, false, err
		}
		// #nosec G703 -- path is the administrator-configured local DB_PATH.
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			if err := rollbackRestoreFiles(path, path+backupRollbackSuffix); err != nil {
				return nil, false, err
			}
		} else if err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}
	if trial > 0 && trial < databaseSchemaVersion {
		return nil, false, errors.New("previous schema trial is not yet accepted")
	}
	restored, err := applyPendingRestore(path)
	if err != nil || restored != nil {
		return restored, false, err
	}
	// #nosec G703 -- path is the administrator-configured local DB_PATH.
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && info.Size() == 0) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	version, err := sqliteSchemaVersion(path)
	if err != nil || version >= databaseSchemaVersion {
		return nil, false, err
	}
	if err := ensureDiskSpace(filepath.Dir(path), 2*info.Size()+(64<<20)); err != nil {
		return nil, false, err
	}
	stage, err := os.MkdirTemp(filepath.Dir(path), ".meridian-schema-*")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(stage)
	// VACUUM INTO includes committed WAL pages and does not copy a shared
	// memory file. There are no controller writers at this point in startup.
	snapshot := filepath.Join(stage, backupDatabaseEntry)
	db, err := sql.Open("sqlite", path+"?mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, false, err
	}
	// #nosec G202 G701 -- snapshot is a private MkdirTemp path safely SQL-quoted by quoteSQLiteString.
	_, err = db.Exec("VACUUM INTO " + quoteSQLiteString(snapshot))
	if err = errors.Join(err, db.Close()); err != nil {
		return nil, false, err
	}
	got, err := sqliteSchemaVersion(snapshot)
	if err != nil || got != version {
		return nil, false, fmt.Errorf("schema snapshot validation: expected %d, got %d: %v", version, got, err)
	}
	if err := hardenDatabaseFilePermissions(snapshot); err != nil {
		return nil, false, err
	}
	// #nosec G304 G703 -- snapshot is a private staging file created by os.MkdirTemp above.
	f, err := os.OpenFile(snapshot, os.O_RDWR, 0)
	if err != nil {
		return nil, false, err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return nil, false, err
	}
	marker, err := json.Marshal(restoreMarker{Files: []string{backupDatabaseEntry}, IncludeTLS: boolPointer(false)})
	if err != nil {
		return nil, false, err
	}
	if err = writePrivateFileAtomic(filepath.Join(stage, "restore.json"), marker); err != nil {
		return nil, false, err
	}
	if err = writePrivateFileAtomic(filepath.Join(stage, "schema-trial"), []byte("pending\n")); err != nil {
		return nil, false, err
	}
	rollback := path + backupRollbackSuffix
	// A crash between directory publication and marker creation leaves the live
	// DB untouched. Reuse the path only for our own uncommitted trial.
	// #nosec G703 -- rollback and marker paths are derived from the administrator-configured local DB_PATH with fixed suffixes.
	if _, err := os.Lstat(rollback); err == nil {
		// #nosec G703 -- fixed sibling marker file inside our private rollback directory.
		if _, err := os.Stat(filepath.Join(rollback, "schema-trial")); err != nil {
			return nil, false, fmt.Errorf("existing rollback must be inspected: %w", err)
		}
		// #nosec G703 -- fixed sibling marker file beside DB_PATH.
		if _, err := os.Lstat(path + backupAppliedSuffix); !errors.Is(err, os.ErrNotExist) {
			return nil, false, errors.New("restore already in progress")
		}
		// #nosec G703 -- removes only our own uncommitted trial staging directory.
		if err := os.RemoveAll(rollback); err != nil {
			return nil, false, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	// #nosec G703 -- atomic rename of private MkdirTemp staging dir to fixed rollback path.
	if err = os.Rename(stage, rollback); err != nil {
		return nil, false, err
	}
	if err = syncDirectory(filepath.Dir(path)); err != nil {
		return nil, false, err
	}
	if err = writePrivateFileAtomic(path+backupAppliedSuffix, []byte(schemaTrialPrefix+strconv.Itoa(databaseSchemaVersion)+"\n")); err != nil {
		return nil, false, err
	}
	return nil, true, nil
}

func (a *App) finishSchemaTrial(ctx context.Context) {
	// Longer than both the 5-minute takeover and the native acceptance
	// worker. A candidate that exits during that interval leaves the journal.
	ticker := time.NewTicker(7 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := runHealthcheckForDatabase(a.dbPath); err != nil {
				continue
			}
			a.backupMu.Lock()
			version, err := schemaTrialVersion(a.dbPath)
			if err == nil && version == databaseSchemaVersion && ctx.Err() == nil {
				err = finalizeAppliedRestore(a.dbPath)
			}
			a.backupMu.Unlock()
			if err == nil {
				return
			}
			log.Printf("schema trial cleanup failed: %v", err)
		}
	}
}
