package main

import (
	"archive/zip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const backupIconPrefix = "node-icons/"

func backupIconName(entry string) (string, bool) {
	name, ok := strings.CutPrefix(entry, backupIconPrefix)
	return name, ok && nodeIconFilenameRE.MatchString(name)
}

// A snapshot, not the changing list of live nodes, defines the icon set.
func referencedNodeIcons(snapshot string) ([]string, error) {
	db, err := sql.Open("sqlite", snapshot+"?mode=ro&_pragma=query_only(1)")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	seen := make(map[string]bool)
	var names []string
	for _, table := range []string{"control_nodes", "host_traffic_state"} {
		exists, err := backupSQLiteColumnExists(db, table, "icon_url")
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		rows, err := db.Query("SELECT DISTINCT icon_url FROM " + table + " WHERE icon_url LIKE '/api/node-icons/%'") // #nosec G202 -- table is one of two fixed names.
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var url string
			if err := rows.Scan(&url); err != nil {
				rows.Close()
				return nil, err
			}
			name := strings.TrimPrefix(url, nodeIconRoute)
			if !nodeIconFilenameRE.MatchString(name) {
				rows.Close()
				return nil, errors.New("无效的上传图标引用")
			}
			if !seen[name] {
				names = append(names, name)
				seen[name] = true
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	sort.Strings(names)
	return names, nil
}

func archiveNodeIcons(z *zip.Writer, files *[]string, size *int64, snapshot, dbPath string) error {
	names, err := referencedNodeIcons(snapshot)
	if err != nil {
		return err
	}
	for _, name := range names {
		data, err := readUploadedNodeIcon(filepath.Join(filepath.Dir(dbPath), "node-icons", name), name)
		if err != nil {
			return fmt.Errorf("无法备份已引用的图标，请重新上传或移除该图标: %w", err)
		}
		if err := addBackupBytes(z, files, size, backupIconPrefix+name, data); err != nil {
			return err
		}
	}
	return nil
}

// Before schema 70 archives contained only references. Keep a valid local
// copy if available, otherwise drop only the dangling reference in the staged
// database. Never change the live database during archive validation.
func reconcileLegacyIcons(snapshot, dbPath string, entries map[string]string) (int64, error) {
	names, err := referencedNodeIcons(snapshot)
	if err != nil || len(names) == 0 {
		return 0, err
	}
	db, err := sql.Open("sqlite", snapshot+"?mode=rw&_pragma=journal_mode(DELETE)")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var cleared int64
	for _, table := range []string{"control_nodes", "host_traffic_state"} {
		ok, err := backupSQLiteColumnExists(tx, table, "icon_url")
		if err != nil {
			return 0, err
		}
		if !ok {
			continue
		}
		for _, name := range names {
			if entries[backupIconPrefix+name] != "" {
				continue
			}
			_, err := readUploadedNodeIcon(filepath.Join(filepath.Dir(dbPath), "node-icons", name), name)
			if err == nil {
				continue
			}
			if !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
			result, err := tx.Exec("UPDATE "+table+" SET icon_name='',icon_url='' WHERE icon_url=?", nodeIconRoute+name) // #nosec G202 -- fixed table names only.
			if err != nil {
				return 0, err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return 0, err
			}
			cleared += n
		}
	}
	return cleared, tx.Commit()
}

func stageNodeIcons(stage, snapshot string, entries map[string]string, schema int) error {
	names, err := referencedNodeIcons(snapshot)
	if err != nil {
		return err
	}
	for _, name := range names {
		source := entries[backupIconPrefix+name]
		if source == "" {
			if schema < 70 {
				continue
			} // Older archives only stored the URL.
			return errors.New("备份缺少已引用的上传图标")
		}
		data, err := readUploadedNodeIcon(source, name)
		if err != nil {
			return err
		}
		if err := writePrivateFileAtomic(filepath.Join(stage, "node-icons", name), data); err != nil {
			return err
		}
	}
	for entry := range entries {
		if name, ok := backupIconName(entry); ok {
			i := sort.SearchStrings(names, name)
			if i == len(names) || names[i] != name {
				return errors.New("备份包含未引用的上传图标")
			}
		}
	}
	return nil
}

// Filenames are content addressed. Never replace a pre-existing icon. Record
// only new files in the rollback journal before making any of them visible.
func planNodeIconRestore(dbPath, pending string, files []string) ([]string, error) {
	var create []string
	for _, entry := range files {
		name, ok := backupIconName(entry)
		if !ok {
			continue
		}
		if _, err := readUploadedNodeIcon(filepath.Join(pending, "node-icons", name), name); err != nil {
			return nil, err
		}
		if _, err := readUploadedNodeIcon(filepath.Join(filepath.Dir(dbPath), "node-icons", name), name); errors.Is(err, os.ErrNotExist) {
			create = append(create, name)
		} else if err != nil {
			return nil, err
		}
	}
	return create, nil
}

func rollbackNewNodeIcons(dbPath, dir string) error {
	// #nosec G304 G703 -- dir is our private rollback directory with fixed restore.json manifest filename.
	data, err := os.ReadFile(filepath.Join(dir, "restore.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var marker restoreMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return err
	}
	for _, name := range marker.CreatedIcons {
		if !nodeIconFilenameRE.MatchString(name) {
			return errors.New("invalid icon rollback entry")
		}
		// #nosec G703 -- name is strictly validated by nodeIconFilenameRE under the private node-icons directory.
		if err := os.Remove(filepath.Join(filepath.Dir(dbPath), "node-icons", name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
