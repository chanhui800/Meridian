package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestControllerUpgradeTrialRollbackAndRestart(t *testing.T) {
	for _, accept := range []bool{false, true} {
		name := "rollback"
		if accept {
			name = "accept"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			old, err := openDB(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := old.db.Exec(`CREATE TABLE fixture(id INTEGER);INSERT INTO fixture VALUES(1);PRAGMA user_version=66`); err != nil {
				t.Fatal(err)
			}
			old.Close()
			_, trial, err := prepareControllerDatabase(path)
			if err != nil || !trial {
				t.Fatal("trial not prepared", err)
			}
			updated, err := openDB(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := updated.db.Exec(`INSERT INTO fixture VALUES(2)`); err != nil {
				t.Fatal(err)
			}
			updated.Close()
			_, trial, err = prepareControllerDatabase(path)
			if err != nil || !trial {
				t.Fatal("candidate restart lost journal", err)
			}
			if v, err := sqliteSchemaVersion(path); err != nil || v != databaseSchemaVersion {
				t.Fatal("ordinary restart reverted data", v, err)
			}
			if accept {
				if err := finalizeAppliedRestore(path); err != nil {
					t.Fatal(err)
				}
			}
			// Previous binaries run applyPendingRestore before the version check.
			if _, err := applyPendingRestore(path); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path + backupAppliedSuffix); !os.IsNotExist(err) {
				t.Fatal("trial marker remains")
			}
			want, rows := 66, 1
			if accept {
				want, rows = databaseSchemaVersion, 2
			}
			if v, err := sqliteSchemaVersion(path); err != nil || v != want {
				t.Fatalf("schema=%d want=%d err=%v", v, want, err)
			}
			live, err := openDB(path)
			if err != nil {
				t.Fatal(err)
			}
			defer live.Close()
			var n int
			if err := live.db.QueryRow(`SELECT count(*) FROM fixture`).Scan(&n); err != nil || n != rows {
				t.Fatalf("rows=%d want=%d err=%v", n, rows, err)
			}
		})
	}
}
