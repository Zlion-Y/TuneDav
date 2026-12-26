package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type App struct {
	db             *sql.DB
	coverDir       string
	dataDir        string
	mu             sync.Mutex
	sources        map[int64]*SourceRuntime
	sourceLoads    map[int64]*runtimeLoad
	cacheMu        sync.Mutex
	healthMu       sync.Mutex
	cache          map[resolveKey]cacheEntry
	inflight       map[resolveKey]*resolveCall
	sourceRevision uint64
	tickets        map[string]mediaTicket
	resolverSlots  chan struct{}
	mediaHTTP      *http.Client
	matchMu        sync.Mutex
	matchCache     map[string]matchEntry
	davNameMu      sync.Mutex
	davNames       map[string]davNameIndex
	davTagMu       sync.Mutex
	davTags        map[davTagKey]*davTagEntry
	discovery      discoveryCache
	updater        *updater
	shares         *shareManager
	limiter        *rateLimiter
	loginMu        sync.Mutex
	loginTry       map[string]*loginState
}

const schema = `
CREATE TABLE IF NOT EXISTS settings(k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS share_settings(protocol TEXT PRIMARY KEY, enabled INTEGER NOT NULL,
  bind TEXT NOT NULL, port INTEGER NOT NULL, username TEXT NOT NULL, secret BLOB);
CREATE TABLE IF NOT EXISTS users(id INTEGER PRIMARY KEY, username TEXT UNIQUE, pass_hash TEXT, ha1 TEXT, role TEXT, created_at INTEGER);
CREATE TABLE IF NOT EXISTS sessions(token TEXT PRIMARY KEY, user_id INTEGER, exp INTEGER);
CREATE TABLE IF NOT EXISTS sources(id INTEGER PRIMARY KEY, name TEXT, script TEXT, url TEXT, subscribe INTEGER DEFAULT 0,
  enabled INTEGER DEFAULT 1, sort_order INTEGER DEFAULT 0, platforms TEXT DEFAULT '', health REAL DEFAULT 50,
  ok_count INTEGER DEFAULT 0, fail_count INTEGER DEFAULT 0, avg_ms INTEGER DEFAULT 0, last_error TEXT DEFAULT '',
  last_check INTEGER DEFAULT 0, created_at INTEGER);
CREATE TABLE IF NOT EXISTS playlists(id INTEGER PRIMARY KEY, name TEXT, kind TEXT, platform TEXT DEFAULT '',
  platform_id TEXT DEFAULT '', cover TEXT DEFAULT '', quality TEXT DEFAULT '', created_at INTEGER, updated_at INTEGER);
CREATE TABLE IF NOT EXISTS tracks(id INTEGER PRIMARY KEY, playlist_id INTEGER DEFAULT 0, seq INTEGER DEFAULT 0,
  mode TEXT, name TEXT, artist TEXT, album TEXT, duration INTEGER DEFAULT 0, platform TEXT DEFAULT '',
  platform_id TEXT DEFAULT '', cover TEXT DEFAULT '', local_path TEXT DEFAULT '', size INTEGER DEFAULT 0,
  ext TEXT DEFAULT '', extra TEXT DEFAULT '{}', fav INTEGER DEFAULT 0);
CREATE INDEX IF NOT EXISTS idx_tracks_playlist ON tracks(playlist_id, seq);
CREATE INDEX IF NOT EXISTS idx_tracks_local ON tracks(local_path);
CREATE INDEX IF NOT EXISTS idx_tracks_platform ON tracks(platform, mode);
CREATE TABLE IF NOT EXISTS local_dirs(id INTEGER PRIMARY KEY, path TEXT UNIQUE, last_scan INTEGER DEFAULT 0, track_count INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS lyrics(track_key TEXT PRIMARY KEY, lrc TEXT, source TEXT, updated_at INTEGER);
CREATE TABLE IF NOT EXISTS audit(id INTEGER PRIMARY KEY, ts INTEGER, ip TEXT, user TEXT, action TEXT, detail TEXT);
CREATE TABLE IF NOT EXISTS ip_rules(id INTEGER PRIMARY KEY, ip TEXT, kind TEXT, note TEXT, created_at INTEGER);
CREATE TABLE IF NOT EXISTS history(id INTEGER PRIMARY KEY, track_id INTEGER, name TEXT, artist TEXT, mode TEXT, ts INTEGER);
`

func openApp(dataDir string) (*App, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	coverDir := filepath.Join(dataDir, "covers")
	if err := os.MkdirAll(coverDir, 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "music.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	a := &App{db: db, coverDir: coverDir, dataDir: dataDir, shares: newShareManager(),
		updater: &updater{},
		sources: make(map[int64]*SourceRuntime), sourceLoads: make(map[int64]*runtimeLoad),
		cache: make(map[resolveKey]cacheEntry), inflight: make(map[resolveKey]*resolveCall),
		tickets: make(map[string]mediaTicket), resolverSlots: make(chan struct{}, 12),
		mediaHTTP: publicMediaClient, matchCache: make(map[string]matchEntry),
		davNames: make(map[string]davNameIndex),
		davTags:  make(map[davTagKey]*davTagEntry),
		limiter:  newRateLimiter(), loginTry: map[string]*loginState{}}
	defaults := map[string]string{
		"quality": "320k", "resolve_mode": "concurrent", "concurrency": "5",
		"source_timeout": "8", "proxy": "1", "preload": "1", "sort_mode": "auto",
		"trust_proxy": "0", "lan_only": "0", "health_interval_min": "30",
		"dav_redirect": "0", "dav_write": "0", "dav_sidecars": "1", "session_days": "30",
	}
	for k, v := range defaults {
		db.Exec(`INSERT OR IGNORE INTO settings(k,v) VALUES(?,?)`, k, v)
	}
	return a, nil
}

func (a *App) setting(k string) string {
	var v string
	a.db.QueryRow(`SELECT v FROM settings WHERE k=?`, k).Scan(&v)
	return v
}
func (a *App) setSetting(k, v string) {
	a.db.Exec(`INSERT INTO settings(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
}
func (a *App) settingInt(k string, def int) int {
	n, err := strconv.Atoi(a.setting(k))
	if err != nil {
		return def
	}
	return n
}
func (a *App) settingBool(k string) bool { return a.setting(k) == "1" }

func (a *App) audit(ip, user, action, detail string) {
	a.db.Exec(`INSERT INTO audit(ts,ip,user,action,detail) VALUES(?,?,?,?,?)`,
		time.Now().Unix(), ip, user, action, detail)
}

type Track struct {
	ID         int64           `json:"id"`
	PlaylistID int64           `json:"playlist_id"`
	Seq        int             `json:"seq"`
	Mode       string          `json:"mode"`
	Name       string          `json:"name"`
	Artist     string          `json:"artist"`
	Album      string          `json:"album"`
	Duration   int             `json:"duration"`
	Platform   string          `json:"platform"`
	PlatformID string          `json:"platform_id"`
	Cover      string          `json:"cover"`
	LocalPath  string          `json:"local_path,omitempty"`
	Size       int64           `json:"size"`
	Ext        string          `json:"ext"`
	Extra      json.RawMessage `json:"extra"`
	Fav        bool            `json:"fav"`
}

func scanTrack(rows interface{ Scan(...any) error }) (*Track, error) {
	t := &Track{}
	var extra string
	var fav int
	err := rows.Scan(&t.ID, &t.PlaylistID, &t.Seq, &t.Mode, &t.Name, &t.Artist, &t.Album,
		&t.Duration, &t.Platform, &t.PlatformID, &t.Cover, &t.LocalPath, &t.Size, &t.Ext, &extra, &fav)
	if err != nil {
		return nil, err
	}
	if extra == "" {
		extra = "{}"
	}
	t.Extra = json.RawMessage(extra)
	t.Fav = fav == 1
	return t, nil
}

const trackCols = `id,playlist_id,seq,mode,name,artist,album,duration,platform,platform_id,cover,local_path,size,ext,extra,fav`

func (a *App) getTrack(id int64) (*Track, error) {
	return scanTrack(a.db.QueryRow(`SELECT `+trackCols+` FROM tracks WHERE id=?`, id))
}

func (a *App) playlistTracks(pid int64) []*Track {
	rows, err := a.db.Query(`SELECT `+trackCols+` FROM tracks WHERE playlist_id=? ORDER BY seq,id`, pid)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*Track
	for rows.Next() {
		if t, err := scanTrack(rows); err == nil {
			out = append(out, t)
		}
	}
	return out
}

func (t *Track) extraMap() map[string]any {
	m := map[string]any{}
	json.Unmarshal(t.Extra, &m)
	return m
}

func fmtDur(sec int) string { return fmt.Sprintf("%d:%02d", sec/60, sec%60) }

func sanitizeFilename(s string) string {
	r := strings.NewReplacer("/", "／", "\\", "＼", ":", "：", "*", "＊", "?", "？",
		`"`, "＂", "<", "＜", ">", "＞", "|", "｜", "\n", " ", "\r", " ")
	return strings.TrimSpace(r.Replace(s))
}
