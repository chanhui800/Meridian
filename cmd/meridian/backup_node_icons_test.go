package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func uploadTestNodeIcon(t *testing.T, app *App, tag string) string {
	t.Helper()
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	f, err := m.CreateFormFile("file", "sample.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("\x89PNG\r\n\x1a\n" + tag)); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", nodeIconRoute+"upload", &b)
	req.Header.Set("Content-Type", m.FormDataContentType())
	w := httptest.NewRecorder()
	app.handleNodeIcons(w, req)
	var result struct {
		URL string `json:"url"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.URL == "" {
		t.Fatalf("upload failed: %d", w.Code)
	}
	return result.URL
}

func TestNodeIconBackupRestoreAndCleanup(t *testing.T) {
	app := newTestApp(t)
	app.dbPath = app.db.dbPath
	if _, err := app.db.db.Exec(`INSERT INTO users(username,password_hash) VALUES('fixture','synthetic')`); err != nil {
		t.Fatal(err)
	}
	u := uploadTestNodeIcon(t, app, "published")
	unused := uploadTestNodeIcon(t, app, "another pending form")
	app.db.pruneUnusedNodeIcons()
	if _, err := app.db.UpdateHostTrafficIcon("sample", u, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.UpdateHostTrafficIcon("missing", nodeIconRoute+strings.Repeat("a", 32)+".png", time.Now()); err == nil {
		t.Fatal("accepted missing icon")
	}
	const phrase = "synthetic-backup-fixture"
	archive, err := app.buildBackup(phrase, false)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := openBackup(archive, phrase)
	if err != nil {
		t.Fatal(err)
	}
	manifest, entries, err := parseBackupArchive(plain)
	if err != nil {
		t.Fatal(err)
	}
	entry := backupIconPrefix + filepath.Base(u)
	if len(entries[entry]) == 0 || entries[backupIconPrefix+filepath.Base(unused)] != nil {
		t.Fatal("backup icon set does not match the snapshot")
	}
	target := filepath.Join(t.TempDir(), "target.db")
	dest, err := openDB(target)
	if err != nil {
		t.Fatal(err)
	}
	panel, err := readBackupPanelSettings(dest.db)
	dest.Close()
	if err != nil {
		t.Fatal(err)
	}
	stage := func() error {
		_, err := writeRestorePending(target, manifest, entries, jwtSecret, app.pm.upstreamHeaderKey, panel, false)
		return err
	}
	good := entries[entry]
	entries[entry] = []byte("wrong")
	if err := stage(); err == nil {
		t.Fatal("accepted mismatched icon")
	}
	entries[entry] = good
	if err := stage(); err != nil {
		t.Fatal(err)
	}
	state, err := applyPendingRestore(target)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(filepath.Dir(target), entry)
	if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, good) {
		t.Fatal("icon was not restored", err)
	}
	if err := rollbackAppliedRestore(target, state); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("rollback retained newly restored icon")
	}
	if err := writePrivateFileAtomic(file, good); err != nil {
		t.Fatal(err)
	}
	if err := stage(); err != nil {
		t.Fatal(err)
	}
	state, err = applyPendingRestore(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := rollbackAppliedRestore(target, state); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, good) {
		t.Fatal("rollback deleted pre-existing icon", err)
	}
}

func TestLegacyMissingIconFallsBackAndBackupCanBeExported(t *testing.T) {
	app := newTestApp(t)
	app.dbPath = app.db.dbPath
	if _, err := app.db.db.Exec(`INSERT INTO users(username,password_hash) VALUES('fixture','synthetic')`); err != nil {
		t.Fatal(err)
	}
	src := uploadTestNodeIcon(t, app, "fixture")
	if _, err := app.db.UpdateHostTrafficIcon("sample", src, time.Now()); err != nil {
		t.Fatal(err)
	}
	const phrase = "synthetic-legacy-input"
	if _, err := app.db.db.Exec(`PRAGMA user_version=69`); err != nil {
		t.Fatal(err)
	}
	raw, err := app.buildBackup(phrase, false)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := openBackup(raw, phrase)
	if err != nil {
		t.Fatal(err)
	}
	manifest, entries, err := parseBackupArchive(plain)
	if err != nil {
		t.Fatal(err)
	}
	manifest.DatabaseSchemaVersion = 69
	entry := backupIconPrefix + filepath.Base(src)
	delete(entries, entry)
	manifest.Files = []string{backupDatabaseEntry}
	target := filepath.Join(t.TempDir(), "target.db")
	dest, err := openDB(target)
	if err != nil {
		t.Fatal(err)
	}
	panel, err := readBackupPanelSettings(dest.db)
	dest.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeRestorePending(target, manifest, entries, jwtSecret, app.pm.upstreamHeaderKey, panel, false); err != nil {
		t.Fatal(err)
	}
	if _, err := applyPendingRestore(target); err != nil {
		t.Fatal(err)
	}
	newDB, err := openDB(target)
	if err != nil {
		t.Fatal(err)
	}
	defer newDB.Close()
	if err := finalizeAppliedRestore(target); err != nil {
		t.Fatal(err)
	}
	state, err := newDB.GetHostTrafficState(time.Now())
	if err != nil || state.IconURL != "" || state.IconName != "" {
		t.Fatal("dangling legacy reference", err)
	}
	after := &App{db: newDB, dbPath: target, pm: NewProxyManager(newDB, bytes.Repeat([]byte{1}, 32))}
	if _, err := after.buildBackup(phrase, false); err != nil {
		t.Fatal("re-export failed", err)
	}
}
