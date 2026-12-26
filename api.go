package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}
func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(v)
}

func (a *App) requireUser(w http.ResponseWriter, r *http.Request) *User {
	u := a.sessionUser(r)
	if u == nil {
		writeErr(w, 401, "未登录")
	}
	return u
}
func (a *App) requireAdmin(w http.ResponseWriter, r *http.Request) *User {
	u := a.requireUser(w, r)
	if u != nil && u.Role != "admin" {
		writeErr(w, 403, "需要管理员权限")
		return nil
	}
	return u
}

func (a *App) apiLogin(w http.ResponseWriter, r *http.Request) {
	ip := a.clientIP(r)
	if a.loginLocked(ip) {
		a.audit(ip, "", "login_locked", "")
		writeErr(w, 429, "登录失败次数过多，已暂时锁定")
		return
	}
	var body struct{ Username, Password string }
	readJSON(r, &body)
	u := a.checkPassword(body.Username, body.Password)
	if u == nil {
		a.loginFailed(ip)
		a.audit(ip, body.Username, "login_fail", "")
		writeErr(w, 401, "用户名或密码错误")
		return
	}
	a.loginSucceeded(ip)
	tok := a.newSession(u)
	http.SetCookie(w, &http.Cookie{Name: "session", Value: tok, Path: "/",
		HttpOnly: true, MaxAge: a.settingInt("session_days", 30) * 86400, SameSite: http.SameSiteLaxMode})
	a.audit(ip, u.Username, "login", "")
	writeJSON(w, 200, map[string]any{"user": u})
}

func (a *App) apiMe(w http.ResponseWriter, r *http.Request) {
	u := a.requireUser(w, r)
	if u == nil {
		return
	}
	writeJSON(w, 200, map[string]any{"user": u, "settings": a.allSettings(), "version": version, "mounts": a.shares.mounts()})
}

func (a *App) apiLogout(w http.ResponseWriter, r *http.Request) {
	if token := sessionToken(r); token != "" {
		if _, err := a.db.ExecContext(r.Context(), `DELETE FROM sessions WHERE token=?`, token); err != nil {
			writeErr(w, 500, "退出失败，请重试")
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: "session", Path: "/", HttpOnly: true,
		MaxAge: -1, Expires: time.Unix(1, 0), SameSite: http.SameSiteLaxMode})
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) allSettings() map[string]string {
	rows, _ := a.db.Query(`SELECT k,v FROM settings`)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		rows.Scan(&k, &v)
		out[k] = v
	}
	return out
}

func (a *App) apiSettings(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	var body map[string]string
	readJSON(r, &body)
	allowed := map[string]bool{"quality": true, "resolve_mode": true, "concurrency": true,
		"source_timeout": true, "proxy": true, "preload": true, "sort_mode": true,
		"trust_proxy": true, "lan_only": true, "health_interval_min": true,
		"dav_redirect": true, "dav_write": true, "dav_sidecars": true, "session_days": true}
	if v, ok := body["sort_mode"]; ok && v != "auto" && v != "manual" {
		writeErr(w, 400, "无效的音源排序方式")
		return
	}
	newSort, changesSort := body["sort_mode"]
	changesSort = changesSort && newSort != a.setting("sort_mode")
	for k, v := range body {
		if allowed[k] {
			a.setSetting(k, v)
		}
	}
	if changesSort {
		a.clearLinks()
	}
	a.audit(a.clientIP(r), u.Username, "settings", fmt.Sprint(body))
	writeJSON(w, 200, map[string]any{"settings": a.allSettings()})
}

// ── 歌单 ──
type Playlist struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Platform   string `json:"platform"`
	PlatformID string `json:"platform_id"`
	Cover      string `json:"cover"`
	Quality    string `json:"quality"`
	TrackCount int    `json:"track_count"`
	UpdatedAt  int64  `json:"updated_at"`
}

func (a *App) apiPlaylists(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	rows, _ := a.db.Query(`SELECT p.id,p.name,p.kind,p.platform,p.platform_id,p.cover,p.quality,p.updated_at,
		(SELECT COUNT(*) FROM tracks t WHERE t.playlist_id=p.id) FROM playlists p ORDER BY p.id`)
	defer rows.Close()
	out := []Playlist{}
	for rows.Next() {
		var p Playlist
		rows.Scan(&p.ID, &p.Name, &p.Kind, &p.Platform, &p.PlatformID, &p.Cover, &p.Quality, &p.UpdatedAt, &p.TrackCount)
		out = append(out, p)
	}
	writeJSON(w, 200, out)
}

// Keep IDs and favorites for songs that are still present after refresh.
func savePlaylistTracks(tx *sql.Tx, pid int64, tracks []*Track) error {
	type songKey struct{ platform, id string }
	type existingTrack struct {
		id       int64
		favorite bool
	}
	old := make(map[songKey][]existingTrack)
	rows, err := tx.Query(`SELECT id,platform,platform_id,fav FROM tracks WHERE playlist_id=? ORDER BY seq,id`, pid)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key songKey
		var track existingTrack
		if err = rows.Scan(&track.id, &key.platform, &key.id, &track.favorite); err != nil {
			rows.Close()
			return err
		}
		if key.platform == "kg" {
			key.id = strings.ToUpper(key.id)
		}
		old[key] = append(old[key], track)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for i, t := range tracks {
		key := songKey{t.Platform, normalizedTrackID(t)}
		if !validTrackID(key.platform, key.id) {
			return fmt.Errorf("歌单包含无效的曲目 ID")
		}
		extra := string(t.Extra)
		if extra == "" {
			extra = "{}"
		}
		previous := old[key]
		if len(previous) > 0 {
			_, err = tx.Exec(`UPDATE tracks SET seq=?,name=?,artist=?,album=?,duration=?,cover=?,extra=? WHERE id=?`, i, t.Name, t.Artist, t.Album, t.Duration, t.Cover, extra, previous[0].id)
			old[key] = previous[1:]
		} else {
			_, err = tx.Exec(`INSERT INTO tracks (playlist_id,seq,mode,name,artist,album,duration,platform,platform_id,cover,extra) VALUES (?,?,'online',?,?,?,?,?,?,?,?)`, pid, i, t.Name, t.Artist, t.Album, t.Duration, t.Platform, t.PlatformID, t.Cover, extra)
		}
		if err != nil {
			return err
		}
	}
	for _, removed := range old {
		for _, t := range removed {
			if t.favorite {
				_, err = tx.Exec(`UPDATE tracks SET playlist_id=0 WHERE id=?`, t.id)
			} else {
				_, err = tx.Exec(`DELETE FROM tracks WHERE id=?`, t.id)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) storePlaylist(ctx context.Context, id int64, platform, platformID string, data *PlaylistData) (int64, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	if id == 0 {
		result, err := tx.Exec(`INSERT INTO playlists(name,kind,platform,platform_id,cover,created_at,updated_at) VALUES (?,'online',?,?,?,?,?)`, data.Name, platform, platformID, data.Cover, now, now)
		if err != nil {
			return 0, err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return 0, err
		}
	} else {
		result, err := tx.Exec(`UPDATE playlists SET name=?,cover=?,updated_at=? WHERE id=?`, data.Name, data.Cover, now, id)
		if err != nil {
			return 0, err
		}
		if count, _ := result.RowsAffected(); count == 0 {
			return 0, sql.ErrNoRows
		}
	}
	if err := savePlaylistTracks(tx, id, data.Tracks); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	a.invalidateDAVNames()
	return id, nil
}

func (a *App) apiImportPlaylist(w http.ResponseWriter, r *http.Request) {
	u := a.requireUser(w, r)
	if u == nil {
		return
	}
	var body struct{ Input, Platform, Kind string }
	if readJSON(r, &body) != nil {
		writeErr(w, 400, "无效的歌单请求")
		return
	}
	platform, id := parsePlaylistInput(body.Input, body.Platform)
	if body.Kind != "" {
		platform, id = body.Platform, discoveryPlaylistID(body.Platform, body.Kind, body.Input)
	}
	if platform == "" || id == "" {
		writeErr(w, 400, "请输入网易云或酷狗歌单链接，也可选择平台后填写数字 ID")
		return
	}
	pd, err := fetchPlaylist(r.Context(), platform, id)
	if err != nil {
		writeErr(w, 502, "导入失败: "+err.Error())
		return
	}
	pid, err := a.storePlaylist(r.Context(), 0, platform, id, pd)
	if err != nil {
		writeErr(w, 500, "无法保存歌单")
		return
	}
	a.audit(a.clientIP(r), u.Username, "playlist_import", platform+":"+id+" "+pd.Name)
	writeJSON(w, 200, map[string]any{"id": pid, "name": pd.Name, "count": len(pd.Tracks)})
}

func (a *App) apiPlaylistDetail(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var p Playlist
	err := a.db.QueryRow(`SELECT id,name,kind,platform,platform_id,cover,quality,updated_at FROM playlists WHERE id=?`, id).
		Scan(&p.ID, &p.Name, &p.Kind, &p.Platform, &p.PlatformID, &p.Cover, &p.Quality, &p.UpdatedAt)
	if err != nil {
		writeErr(w, 404, "歌单不存在")
		return
	}
	writeJSON(w, 200, map[string]any{"playlist": p, "tracks": a.playlistTracks(id)})
}

func (a *App) apiPlaylistAction(w http.ResponseWriter, r *http.Request) {
	u := a.requireUser(w, r)
	if u == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	action := r.PathValue("action")
	switch action {
	case "refresh":
		var platform, pid string
		if err := a.db.QueryRow(`SELECT platform,platform_id FROM playlists WHERE id=?`, id).Scan(&platform, &pid); err != nil {
			writeErr(w, 404, "歌单不存在")
			return
		}
		pd, err := fetchPlaylist(r.Context(), platform, pid)
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		if _, err := a.storePlaylist(r.Context(), id, platform, pid, pd); err != nil {
			writeErr(w, 500, "无法更新歌单")
			return
		}
		writeJSON(w, 200, map[string]any{"count": len(pd.Tracks)})
	case "delete":
		a.db.Exec(`DELETE FROM tracks WHERE playlist_id=?`, id)
		a.db.Exec(`DELETE FROM playlists WHERE id=?`, id)
		a.invalidateDAVNames()
		a.audit(a.clientIP(r), u.Username, "playlist_delete", strconv.FormatInt(id, 10))
		writeJSON(w, 200, map[string]any{"ok": true})
	case "rename":
		var body struct{ Name, Quality string }
		readJSON(r, &body)
		if body.Name != "" {
			a.db.Exec(`UPDATE playlists SET name=? WHERE id=?`, body.Name, id)
		}
		a.db.Exec(`UPDATE playlists SET quality=? WHERE id=?`, body.Quality, id)
		writeJSON(w, 200, map[string]any{"ok": true})
	default:
		writeErr(w, 404, "未知操作")
	}
}

// ── 搜索 ──
func (a *App) apiSearch(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	platform := r.URL.Query().Get("platform")
	if q == "" || len([]rune(q)) > 100 {
		writeErr(w, 400, "请输入 1 至 100 个字符的关键词")
		return
	}
	if platform == "local" {
		rows, _ := a.db.Query(`SELECT `+trackCols+` FROM tracks WHERE mode='local' AND (name LIKE ? OR artist LIKE ?) LIMIT 100`,
			"%"+q+"%", "%"+q+"%")
		defer rows.Close()
		out := []*Track{}
		for rows.Next() {
			if t, err := scanTrack(rows); err == nil {
				out = append(out, t)
			}
		}
		writeJSON(w, 200, out)
		return
	}
	platforms := searchPlatformOrder
	if platform != "" && platform != "all" {
		if platformNames[platform] == "" {
			writeErr(w, 400, "仅支持网易云和酷狗搜索")
			return
		}
		platforms = []string{platform}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	out := []*Track{}
	seen := map[string]bool{}
	success := 0
	for i, result := range searchPlatforms(ctx, platforms, q, 30) {
		if result.err != nil {
			w.Header().Add("X-TuneDav-Search-Failed", platforms[i])
			continue
		}
		success++
		for _, track := range result.tracks {
			if !validTrackID(track.Platform, track.PlatformID) {
				continue
			}
			key := track.Platform + ":" + normalizedTrackID(track)
			if !seen[key] {
				seen[key] = true
				out = append(out, track)
			}
		}
	}
	if success == 0 {
		writeErr(w, 502, "搜索平台暂不可用，请稍后重试")
		return
	}

	writeJSON(w, 200, out)
}

// ── 播放 ──
func (a *App) apiPlay(w http.ResponseWriter, r *http.Request) {
	user := a.requireUser(w, r)
	if user == nil {
		return
	}
	if !a.limiter.allow("resolve:"+a.clientIP(r), 120) {
		writeErr(w, 429, "请求太频繁")
		return
	}
	var body struct {
		TrackID int64  `json:"track_id"`
		Track   *Track `json:"track"`
		Quality string `json:"quality"`
		Next    *Track `json:"next"`
		Refresh bool   `json:"refresh"`
		Proxy   bool   `json:"proxy"`
	}
	if readJSON(r, &body) != nil {
		writeErr(w, 400, "无效的播放请求")
		return
	}
	t := body.Track
	if body.TrackID > 0 {
		var err error
		t, err = a.getTrack(body.TrackID)
		if err != nil {
			writeErr(w, 404, "曲目不存在")
			return
		}
	} else if t != nil {
		if t.Mode != "online" {
			writeErr(w, 400, "本地曲目需要曲目 ID")
			return
		}
		t.ID, t.PlaylistID = 0, 0
	}
	if t == nil {
		writeErr(w, 400, "缺少曲目")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if t.Mode == "local" {
		writeJSON(w, 200, map[string]any{"url": fmt.Sprintf("/api/stream/%d", t.ID), "quality": t.Ext})
		return
	}
	if !validTrackID(t.Platform, t.PlatformID) {
		writeErr(w, 400, "仅支持具有有效 ID 的网易云或酷狗曲目")
		return
	}
	quality := a.trackQuality(t, body.Quality)
	var skip int64
	if body.Refresh {
		if cached, ok := a.cachedLink(t, quality); ok {
			a.invalidateLink(t, quality, cached.URL)
			skip = cached.SourceID
		}
	}
	res, err := a.resolveTrack(r.Context(), t, quality, skip)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	if body.Proxy || a.settingBool("proxy") {
		res.URL = a.issueMediaTicket(user.ID, t, quality)
	}
	if !body.Refresh {
		if body.Next != nil {
			if body.Next.ID > 0 {
				body.Next, _ = a.getTrack(body.Next.ID)
			} else {
				body.Next.PlaylistID = 0
			}
			a.preloadTracks([]*Track{body.Next})
		}
		a.db.Exec(`INSERT INTO history(track_id,name,artist,mode,ts) VALUES(?,?,?,?,?)`, t.ID, t.Name, t.Artist, t.Mode, time.Now().Unix())
	}
	writeJSON(w, 200, res)
}

func (a *App) apiStream(w http.ResponseWriter, r *http.Request) {
	if a.sessionUser(r) == nil && a.davAuth(r) == nil {
		write401(w)
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	t, err := a.getTrack(id)
	if err != nil || t.Mode != "local" {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(t.LocalPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, filepath.Base(t.LocalPath), info.ModTime(), f)
}

func (a *App) apiCover(w http.ResponseWriter, r *http.Request) {
	if a.sessionUser(r) == nil {
		writeErr(w, 401, "未登录")
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	t, err := a.getTrack(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, ct, redirect := a.coverFor(t)
	if redirect != "" {
		http.Redirect(w, r, redirect, http.StatusFound)
		return
	}
	if len(data) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(data)
}

func (a *App) apiLyric(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	var body struct {
		TrackID int64  `json:"track_id"`
		Track   *Track `json:"track"`
	}
	readJSON(r, &body)
	t := body.Track
	if body.TrackID > 0 {
		var err error
		t, err = a.getTrack(body.TrackID)
		if err != nil {
			writeErr(w, 404, "曲目不存在")
			return
		}
	}
	if t == nil {
		writeErr(w, 400, "缺少曲目")
		return
	}
	if body.TrackID <= 0 && (t.Mode != "online" || !validTrackID(t.Platform, t.PlatformID)) {
		writeErr(w, 400, "无效的在线曲目")
		return
	}
	lrc := a.lyricFor(r.Context(), t)
	writeJSON(w, 200, map[string]any{"lrc": lrc, "lines": parseLRC(lrc)})
}

func (a *App) apiFav(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	var body struct {
		TrackID int64 `json:"track_id"`
		Fav     bool  `json:"fav"`
	}
	readJSON(r, &body)
	fav := 0
	if body.Fav {
		fav = 1
	}
	a.db.Exec(`UPDATE tracks SET fav=? WHERE id=?`, fav, body.TrackID)
	a.invalidateDAVNames()
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) apiFavorites(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	rows, _ := a.db.Query(`SELECT ` + trackCols + ` FROM tracks WHERE fav=1 ORDER BY id DESC`)
	defer rows.Close()
	out := []*Track{}
	for rows.Next() {
		if t, err := scanTrack(rows); err == nil {
			out = append(out, t)
		}
	}
	writeJSON(w, 200, out)
}

// ── 本地曲库 ──
func (a *App) apiLocalDirs(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	if r.Method == "POST" {
		u := a.requireAdmin(w, r)
		if u == nil {
			return
		}
		var body struct{ Path string }
		readJSON(r, &body)
		if body.Path == "" {
			writeErr(w, 400, "缺少路径")
			return
		}
		if info, err := os.Stat(body.Path); err != nil || !info.IsDir() {
			writeErr(w, 400, "目录不存在: "+body.Path)
			return
		}
		res, err := a.db.Exec(`INSERT OR IGNORE INTO local_dirs(path) VALUES(?)`, body.Path)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		id, _ := res.LastInsertId()
		if id == 0 {
			a.db.QueryRow(`SELECT id FROM local_dirs WHERE path=?`, body.Path).Scan(&id)
		}
		count, err := a.scanLocalDir(id, body.Path)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		a.audit(a.clientIP(r), u.Username, "local_dir_add", body.Path)
		writeJSON(w, 200, map[string]any{"id": id, "count": count})
		return
	}
	rows, _ := a.db.Query(`SELECT id,path,last_scan,track_count FROM local_dirs ORDER BY id`)
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, lastScan int64
		var path string
		var count int
		rows.Scan(&id, &path, &lastScan, &count)
		out = append(out, map[string]any{"id": id, "path": path, "last_scan": lastScan, "track_count": count})
	}
	writeJSON(w, 200, out)
}

func (a *App) apiLocalAction(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	action := r.PathValue("action")
	var path string
	if err := a.db.QueryRow(`SELECT path FROM local_dirs WHERE id=?`, id).Scan(&path); err != nil {
		writeErr(w, 404, "目录不存在")
		return
	}
	switch action {
	case "scan":
		count, err := a.scanLocalDir(id, path)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"count": count})
	case "delete":
		a.db.Exec(`DELETE FROM tracks WHERE mode='local' AND local_path LIKE ?`, path+"%")
		a.invalidateDAVNames()
		a.db.Exec(`DELETE FROM local_dirs WHERE id=?`, id)
		a.audit(a.clientIP(r), u.Username, "local_dir_delete", path)
		writeJSON(w, 200, map[string]any{"ok": true})
	}
}

func (a *App) apiLocalTracks(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	writeJSON(w, 200, a.localTracks())
}

// ── 音源管理 ──
func (a *App) apiSources(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	writeJSON(w, 200, a.listSources())
}

func (a *App) apiImportSource(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	var body struct {
		Name      string `json:"name"`
		Script    string `json:"script"`
		URL       string `json:"url"`
		Subscribe bool   `json:"subscribe"`
	}
	readJSON(r, &body)
	script := body.Script
	if script == "" && body.URL != "" {
		var err error
		script, err = fetchScriptURL(body.URL)
		if err != nil {
			writeErr(w, 502, "拉取脚本失败: "+err.Error())
			return
		}
	}
	s, err := a.importSource(body.Name, script, body.URL, body.Subscribe)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	a.audit(a.clientIP(r), u.Username, "source_import", s.Name)
	writeJSON(w, 200, s)
}

func (a *App) apiSourceAction(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id <= 0 {
		writeErr(w, 404, "音源不存在")
		return
	}
	switch r.PathValue("action") {
	case "toggle", "delete":
		query := `UPDATE sources SET enabled=1-enabled WHERE id=?`
		deleting := r.PathValue("action") == "delete"
		if deleting {
			query = `DELETE FROM sources WHERE id=?`
		}
		result, err := a.db.ExecContext(r.Context(), query, id)
		if err != nil {
			writeErr(w, 500, "更新音源失败")
			return
		}
		if count, _ := result.RowsAffected(); count == 0 {
			writeErr(w, 404, "音源不存在")
			return
		}
		if deleting {
			a.dropRuntime(id)
			a.audit(a.clientIP(r), u.Username, "source_delete", strconv.FormatInt(id, 10))
		}
	case "check":
		found := false
		for _, s := range a.listSources() {
			if s.ID == id {
				a.healthCheckSource(s)
				found = true
				break
			}
		}
		if !found {
			writeErr(w, 404, "音源不存在")
			return
		}
	case "move":
		var body struct{ Dir, Position int }
		if readJSON(r, &body) != nil || body.Position < 0 || (body.Position == 0) == (body.Dir == 0) {
			writeErr(w, 400, "请指定移动方向或目标位置")
			return
		}
		if err := a.moveSource(r.Context(), id, body.Dir, body.Position); err != nil {
			switch {
			case errors.Is(err, sql.ErrNoRows):
				writeErr(w, 404, "音源不存在")
			case errors.Is(err, errSourcePosition):
				writeErr(w, 400, err.Error())
			default:
				writeErr(w, 500, "保存音源顺序失败")
			}
			return
		}
	default:
		writeErr(w, 404, "未知操作")
		return
	}
	if action := r.PathValue("action"); action != "check" {
		a.clearLinks()
	}
	writeJSON(w, 200, a.listSources())
}

func (a *App) apiCheckAllSources(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	if r.Method == http.MethodGet {
		running := !a.healthMu.TryLock()
		if !running {
			a.healthMu.Unlock()
		}
		writeJSON(w, 200, map[string]bool{"running": running})
		return
	}
	if a.healthMu.TryLock() {
		go func() {
			defer a.healthMu.Unlock()
			a.checkEnabledSources()
		}()
	}
	writeJSON(w, 200, map[string]any{"ok": true, "msg": "后台检测中", "running": true})
}

// ── 用户与风控 ──
func (a *App) apiUsers(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	if r.Method == "POST" {
		var body struct{ Username, Password, Role string }
		readJSON(r, &body)
		if body.Role != "admin" && body.Role != "write" && body.Role != "read" {
			body.Role = "read"
		}
		if err := a.createUser(body.Username, body.Password, body.Role); err != nil {
			writeErr(w, 400, "创建失败: "+err.Error())
			return
		}
		a.audit(a.clientIP(r), u.Username, "user_create", body.Username+" "+body.Role)
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	rows, _ := a.db.Query(`SELECT id,username,role FROM users ORDER BY id`)
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		var usr User
		rows.Scan(&usr.ID, &usr.Username, &usr.Role)
		out = append(out, usr)
	}
	writeJSON(w, 200, out)
}

func (a *App) apiUserDelete(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id == u.ID {
		writeErr(w, 400, "不能删除自己")
		return
	}
	a.db.Exec(`DELETE FROM users WHERE id=?`, id)
	a.db.Exec(`DELETE FROM sessions WHERE user_id=?`, id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) apiChangePassword(w http.ResponseWriter, r *http.Request) {
	u := a.requireUser(w, r)
	if u == nil {
		return
	}
	var body struct{ Old, New string }
	readJSON(r, &body)
	if a.checkPassword(u.Username, body.Old) == nil {
		writeErr(w, 401, "原密码错误")
		return
	}
	if len(body.New) < 6 {
		writeErr(w, 400, "新密码至少 6 位")
		return
	}
	hash, _ := bcryptHash(body.New)
	a.db.Exec(`UPDATE users SET pass_hash=?,ha1=? WHERE id=?`, hash, ha1Of(u.Username, body.New), u.ID)
	a.audit(a.clientIP(r), u.Username, "password_change", "")
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) apiIPRules(w http.ResponseWriter, r *http.Request) {
	u := a.requireAdmin(w, r)
	if u == nil {
		return
	}
	if r.Method == "POST" {
		var body struct{ IP, Kind, Note string }
		readJSON(r, &body)
		if body.Kind != "allow" && body.Kind != "deny" {
			writeErr(w, 400, "kind 必须是 allow/deny")
			return
		}
		a.db.Exec(`INSERT INTO ip_rules(ip,kind,note,created_at) VALUES(?,?,?,?)`,
			body.IP, body.Kind, body.Note, time.Now().Unix())
		a.audit(a.clientIP(r), u.Username, "ip_rule_add", body.Kind+" "+body.IP)
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	rows, _ := a.db.Query(`SELECT id,ip,kind,note,created_at FROM ip_rules ORDER BY id DESC`)
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, ts int64
		var ip, kind, note string
		rows.Scan(&id, &ip, &kind, &note, &ts)
		out = append(out, map[string]any{"id": id, "ip": ip, "kind": kind, "note": note, "created_at": ts})
	}
	writeJSON(w, 200, out)
}

func (a *App) apiIPRuleDelete(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	a.db.Exec(`DELETE FROM ip_rules WHERE id=?`, id)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *App) apiAudit(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	if r.Method == "DELETE" {
		a.db.Exec(`DELETE FROM audit`)
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	rows, _ := a.db.Query(`SELECT id,ts,ip,user,action,detail FROM audit ORDER BY id DESC LIMIT 200`)
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, ts int64
		var ip, user, action, detail string
		rows.Scan(&id, &ts, &ip, &user, &action, &detail)
		out = append(out, map[string]any{"id": id, "ts": ts, "ip": ip, "user": user, "action": action, "detail": detail})
	}
	writeJSON(w, 200, out)
}
