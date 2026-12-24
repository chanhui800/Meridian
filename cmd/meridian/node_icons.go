package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"meridian/web"
)

const (
	maxNodeIconBytes    = 512 << 10
	nodeIconUploadGrace = 24 * time.Hour
	nodeIconRoute       = "/api/node-icons/"
)

// Keep validation and publishing the DB reference under the same lock as
// cleanup. An upload can live in an unsaved browser form during the grace time.
func (d *DB) lockNodeIconReference(url string) (func(), error) {
	file, uploaded := strings.CutPrefix(url, nodeIconRoute)
	if !uploaded {
		return func() {}, nil
	}
	d.nodeIconMu.Lock()
	if !nodeIconFilenameRE.MatchString(file) {
		d.nodeIconMu.Unlock()
		return nil, errors.New("invalid uploaded node icon")
	}
	if _, err := readUploadedNodeIcon(filepath.Join(filepath.Dir(d.dbPath), "node-icons", file), file); err != nil {
		d.nodeIconMu.Unlock()
		return nil, errors.New("上传图标已过期或不可用，请重新上传")
	}
	return d.nodeIconMu.Unlock, nil
}

func readUploadedNodeIcon(path, name string) ([]byte, error) {
	if !nodeIconFilenameRE.MatchString(name) {
		return nil, errors.New("invalid icon file name")
	}
	// #nosec G703 -- name is strictly validated by nodeIconFilenameRE under the private node-icons directory.
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > maxNodeIconBytes {
		return nil, errors.New("invalid icon file")
	}
	// #nosec G304 G703 -- path is a regex-validated regular file verified by os.Lstat and SHA-256 content hash.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxNodeIconBytes+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp"}[http.DetectContentType(data)]
	if len(data) > maxNodeIconBytes || name != hex.EncodeToString(sum[:16])+ext {
		return nil, errors.New("uploaded icon data mismatch")
	}
	return data, nil
}

var nodeIconFilenameRE = regexp.MustCompile(`^[a-f0-9]{32}\.(png|jpg|webp)$`)
var nodeLogoCatalog struct {
	once   sync.Once
	byFile map[string]providerLogo
	items  []providerLogo
	err    error
}

type providerLogo struct {
	Name   string `json:"name"`
	Domain string `json:"domain"`
	File   string `json:"file"`
}

func loadProviderLogoCatalog() ([]providerLogo, map[string]providerLogo, error) {
	nodeLogoCatalog.once.Do(func() {
		data, err := web.ProviderLogos.ReadFile("provider-logos/index.json")
		if err != nil {
			nodeLogoCatalog.err = err
			return
		}
		if err = json.Unmarshal(data, &nodeLogoCatalog.items); err != nil {
			nodeLogoCatalog.err = err
			return
		}
		nodeLogoCatalog.byFile = make(map[string]providerLogo, len(nodeLogoCatalog.items))
		for _, item := range nodeLogoCatalog.items {
			if item.File == "" || strings.ContainsAny(item.File, `/\\`) || filepath.Base(item.File) != item.File {
				nodeLogoCatalog.err = errors.New("invalid provider logo catalog")
				return
			}
			nodeLogoCatalog.byFile[item.File] = item
		}
	})
	return nodeLogoCatalog.items, nodeLogoCatalog.byFile, nodeLogoCatalog.err
}

func normalizeNodeIconSelection(name, iconURL string) (string, string, error) {
	name, err := normalizeSiteIconName(name)
	if err != nil {
		return "", "", err
	}
	iconURL = strings.TrimSpace(iconURL)
	if name == "" && iconURL == "" {
		return "", "", nil
	}
	if strings.HasPrefix(iconURL, "/api/provider-logos/") {
		file := strings.TrimPrefix(iconURL, "/api/provider-logos/")
		_, allowed, err := loadProviderLogoCatalog()
		if err != nil {
			return "", "", err
		}
		item, ok := allowed[file]
		if !ok || strings.Contains(file, "/") {
			return "", "", errors.New("unknown provider logo")
		}
		if name == "" {
			name = item.Name
		}
		return name, iconURL, nil
	}
	if strings.HasPrefix(iconURL, "/api/node-icons/") {
		file := strings.TrimPrefix(iconURL, "/api/node-icons/")
		if !nodeIconFilenameRE.MatchString(file) {
			return "", "", errors.New("invalid uploaded node icon")
		}
		return name, iconURL, nil
	}
	if iconURL == "" {
		return "", "", errors.New("icon url is required")
	}
	if strings.Contains(iconURL, "#") {
		return "", "", errors.New("icon url cannot contain a fragment")
	}
	iconURL, err = normalizeSiteIconURL(iconURL)
	if err != nil {
		return "", "", err
	}
	if strings.EqualFold(filepath.Ext(strings.SplitN(iconURL, "?", 2)[0]), ".svg") {
		return "", "", errors.New("SVG node icons are not allowed")
	}
	return name, iconURL, nil
}

func (a *App) handleProviderLogos(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/provider-logos")
	items, allowed, err := loadProviderLogoCatalog()
	if err != nil {
		a.jsonErr(w, http.StatusInternalServerError, "provider catalog unavailable")
		return
	}
	if path != "" && path != "/" {
		file := strings.TrimPrefix(path, "/")
		if _, ok := allowed[file]; !ok || strings.Contains(file, "/") {
			http.NotFound(w, r)
			return
		}
		data, err := web.ProviderLogos.ReadFile("provider-logos/logos/" + file)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		setNodeIconHeaders(w, "image/png")
		// #nosec G705 -- embedded allowlisted PNG bytes served with image/png, nosniff, and sandbox CSP.
		_, _ = w.Write(data)
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	providers := make([]map[string]string, 0)
	for _, item := range items {
		if q == "" || strings.Contains(strings.ToLower(item.Name), q) || strings.Contains(strings.ToLower(item.Domain), q) {
			providers = append(providers, map[string]string{"name": item.Name, "domain": item.Domain, "url": "/api/provider-logos/" + item.File})
		}
	}
	a.jsonOK(w, map[string]interface{}{"providers": providers})
}

func setNodeIconHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
}

func (a *App) handleNodeIcons(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/node-icons/upload" {
		if r.Method != http.MethodPost {
			a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxNodeIconBytes+(64<<10))
		if err := r.ParseMultipartForm(maxNodeIconBytes); err != nil {
			a.jsonErr(w, http.StatusBadRequest, "icon upload must be at most 512 KiB")
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		file, header, err := r.FormFile("file")
		if err != nil {
			a.jsonErr(w, http.StatusBadRequest, "file is required")
			return
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, maxNodeIconBytes+1))
		if err != nil || len(data) == 0 || len(data) > maxNodeIconBytes {
			a.jsonErr(w, http.StatusBadRequest, "icon upload must be between 1 byte and 512 KiB")
			return
		}
		detected := http.DetectContentType(data)
		ext := ""
		switch detected {
		case "image/png":
			ext = "png"
		case "image/jpeg":
			ext = "jpg"
		case "image/webp":
			ext = "webp"
		default:
			a.jsonErr(w, http.StatusBadRequest, "only PNG, JPEG, and WebP icons are allowed")
			return
		}
		sum := sha256.Sum256(data)
		filename := hex.EncodeToString(sum[:16]) + "." + ext
		dir := filepath.Join(filepath.Dir(a.db.dbPath), "node-icons")
		a.db.nodeIconMu.Lock()
		defer a.db.nodeIconMu.Unlock()
		if err = os.MkdirAll(dir, 0700); err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "icon storage unavailable")
			return
		}
		// #nosec G302 -- 0700 is required for owner-only directory traversal on node-icons storage.
		if err = os.Chmod(dir, 0700); err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "icon storage unavailable")
			return
		}
		iconPath := filepath.Join(dir, filename)
		if err = writePrivateFileAtomic(iconPath, data); err != nil {
			a.jsonErr(w, http.StatusInternalServerError, "icon storage unavailable")
			return
		}
		stem := strings.TrimSuffix(filepath.Base(header.Filename), filepath.Ext(header.Filename))
		stem, _ = normalizeSiteIconName(strings.TrimSpace(stem))
		if runes := []rune(stem); len(runes) > 64 {
			stem = string(runes[:64])
		}
		a.jsonOK(w, map[string]string{"url": "/api/node-icons/" + filename, "name": stem})
		return
	}
	if r.Method != http.MethodGet {
		a.jsonErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	file := strings.TrimPrefix(r.URL.Path, "/api/node-icons/")
	if !nodeIconFilenameRE.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	dir := filepath.Join(filepath.Dir(a.db.dbPath), "node-icons")
	data, err := readUploadedNodeIcon(filepath.Join(dir, file), file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := "application/octet-stream"
	switch strings.ToLower(filepath.Ext(file)) {
	case ".png":
		ct = "image/png"
	case ".jpg":
		ct = "image/jpeg"
	case ".webp":
		ct = "image/webp"
	}
	setNodeIconHeaders(w, ct)
	// #nosec G705 -- magic-byte and SHA-256 verified image bytes served with strict image Content-Type, nosniff, and sandbox CSP.
	_, _ = w.Write(data)
}

func (d *DB) UpdateControlNodeIcon(id int64, iconName, iconURL string, now time.Time) (ControlNode, error) {
	if id <= 0 {
		return ControlNode{}, errNodeNotFound
	}
	name, normalizedURL, err := normalizeNodeIconSelection(iconName, iconURL)
	if err != nil {
		return ControlNode{}, err
	}
	release, err := d.lockNodeIconReference(normalizedURL)
	if err != nil {
		return ControlNode{}, err
	}
	defer release()
	res, err := d.db.Exec(
		`UPDATE control_nodes SET icon_name=?, icon_url=?, updated_at_ms=? WHERE id=?`,
		name, normalizedURL, now.UnixMilli(), id,
	)
	if err != nil {
		return ControlNode{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return ControlNode{}, err
	}
	if affected == 0 {
		return ControlNode{}, errNodeNotFound
	}
	return d.controlNodeByID(id, now)
}

func (d *DB) pruneUnusedNodeIcons() {
	d.nodeIconMu.Lock()
	defer d.nodeIconMu.Unlock()
	dir := filepath.Join(filepath.Dir(d.dbPath), "node-icons")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	rows, err := d.db.Query("SELECT icon_url FROM control_nodes WHERE icon_url!='' UNION SELECT icon_url FROM host_traffic_state WHERE icon_url!=''")
	if err != nil {
		return
	}
	keep := map[string]bool{}
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return
		}
		if strings.HasPrefix(u, "/api/node-icons/") {
			keep[strings.TrimPrefix(u, "/api/node-icons/")] = true
		}
	}
	if err := rows.Close(); err != nil || rows.Err() != nil {
		return
	}
	cutoff := time.Now().Add(-nodeIconUploadGrace)
	for _, entry := range entries {
		if !entry.IsDir() && nodeIconFilenameRE.MatchString(entry.Name()) && !keep[entry.Name()] {
			if info, err := entry.Info(); err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
				continue
			}
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
