package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dhowden/tag"
)

var audioExts = map[string]bool{
	".mp3": true, ".flac": true, ".m4a": true, ".aac": true, ".ogg": true,
	".opus": true, ".wav": true, ".ape": true, ".wma": true, ".aiff": true,
}

func (a *App) scanLocalDir(dirID int64, root string) (int, error) {
	defer a.invalidateDAVNames()
	seen := map[string]bool{}
	count := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if !audioExts[ext] {
			return nil
		}
		seen[path] = true
		info, err := d.Info()
		if err != nil {
			return nil
		}
		// 增量：已入库且大小未变则跳过
		var existID, existSize int64
		err = a.db.QueryRow(`SELECT id,size FROM tracks WHERE local_path=?`, path).Scan(&existID, &existSize)
		if err == nil && existSize == info.Size() {
			count++
			return nil
		}
		t := readLocalTrack(path, info.Size())
		if err == nil {
			a.db.Exec(`UPDATE tracks SET name=?,artist=?,album=?,size=?,ext=? WHERE id=?`,
				t.Name, t.Artist, t.Album, t.Size, t.Ext, existID)
		} else {
			a.db.Exec(`INSERT INTO tracks(playlist_id,seq,mode,name,artist,album,duration,cover,local_path,size,ext,extra)
				VALUES(0,0,'local',?,?,?,?,?,?,?,?,?)`,
				t.Name, t.Artist, t.Album, t.Duration, t.Cover, path, t.Size, t.Ext, string(t.Extra))
		}
		count++
		return nil
	})
	if err != nil {
		return count, err
	}
	// 清理已删除文件
	rows, _ := a.db.Query(`SELECT id,local_path FROM tracks WHERE mode='local' AND local_path LIKE ?`, root+"%")
	var toDelete []int64
	for rows.Next() {
		var id int64
		var p string
		rows.Scan(&id, &p)
		if !seen[p] {
			toDelete = append(toDelete, id)
		}
	}
	rows.Close()
	for _, id := range toDelete {
		a.db.Exec(`DELETE FROM tracks WHERE id=?`, id)
	}
	a.db.Exec(`UPDATE local_dirs SET last_scan=?,track_count=? WHERE id=?`, time.Now().Unix(), count, dirID)
	return count, nil
}

func readLocalTrack(path string, size int64) *Track {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	t := &Track{Mode: "local", Name: base, LocalPath: path, Size: size,
		Ext: strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), "."), Extra: json.RawMessage(`{}`)}
	// 文件名解析 "歌手 - 歌名"
	if parts := strings.SplitN(base, " - ", 2); len(parts) == 2 {
		t.Artist = strings.TrimSpace(parts[0])
		t.Name = strings.TrimSpace(parts[1])
	}
	f, err := os.Open(path)
	if err != nil {
		return t
	}
	defer f.Close()
	m, err := tag.ReadFrom(f)
	if err != nil {
		return t
	}
	if m.Title() != "" {
		t.Name = m.Title()
	}
	if m.Artist() != "" {
		t.Artist = m.Artist()
	}
	if m.Album() != "" {
		t.Album = m.Album()
	}
	return t
}

func (a *App) localTracks() []*Track {
	rows, err := a.db.Query(`SELECT ` + trackCols + ` FROM tracks WHERE mode='local' ORDER BY artist,album,name`)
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

// ── 封面/歌词匹配 ──
func trackKey(t *Track) string {
	if t.Mode == "online" {
		return t.Platform + ":" + t.PlatformID
	}
	h := sha256.Sum256([]byte(t.LocalPath))
	return "local:" + hex.EncodeToString(h[:8])
}

// 封面：同目录 cover.jpg → 内嵌 → 平台匹配缓存文件 → 在线封面 URL
func (a *App) coverFor(t *Track) (data []byte, contentType string, redirect string) {
	cacheFile := filepath.Join(a.coverDir, strings.ReplaceAll(trackKey(t), ":", "_")+".jpg")
	if b, err := os.ReadFile(cacheFile); err == nil && len(b) > 0 {
		return b, "image/jpeg", ""
	}
	if t.Mode == "local" {
		dir := filepath.Dir(t.LocalPath)
		for _, name := range []string{"cover.jpg", "cover.png", "folder.jpg", "album.jpg",
			strings.TrimSuffix(filepath.Base(t.LocalPath), filepath.Ext(t.LocalPath)) + ".jpg"} {
			if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil && len(b) > 0 {
				ct := "image/jpeg"
				if strings.HasSuffix(name, ".png") {
					ct = "image/png"
				}
				return b, ct, ""
			}
		}
		if f, err := os.Open(t.LocalPath); err == nil {
			defer f.Close()
			if m, err := tag.ReadFrom(f); err == nil {
				if pic := m.Picture(); pic != nil && len(pic.Data) > 0 {
					os.WriteFile(cacheFile, pic.Data, 0o644)
					return pic.Data, pic.MIMEType, ""
				}
			}
		}
		// 平台匹配
		if matched := a.matchOnline(context.Background(), t, searchPlatformOrder); matched != nil && matched.Cover != "" {
			if b := downloadBytes(matched.Cover); len(b) > 0 {
				os.WriteFile(cacheFile, b, 0o644)
				return b, "image/jpeg", ""
			}
		}
		return nil, "", ""
	}
	if t.Cover != "" {
		return nil, "", t.Cover
	}
	return nil, "", ""
}

func downloadBytes(rawURL string) []byte {
	return downloadCover(context.Background(), rawURL)
}

func downloadCover(parent context.Context, rawURL string) []byte {
	u, err := mediaURL(rawURL)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", browserUA)
	resp, err := publicMediaClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil || len(b) > 4<<20 || !strings.HasPrefix(http.DetectContentType(b), "image/") {
		return nil
	}
	return b
}

type matchEntry struct {
	track *Track
	exp   time.Time
}

func normalizedMusicText(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= '！' && r <= '～' {
			r -= 0xfee0
		}
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, stripHTML(text))
}

func artistsOverlap(left, right string) bool {
	separator := func(r rune) bool { return strings.ContainsRune("/、&;，；／", r) }
	for _, a := range strings.FieldsFunc(left, separator) {
		name := normalizedMusicText(a)
		if name == "" {
			continue
		}
		for _, b := range strings.FieldsFunc(right, separator) {
			if name == normalizedMusicText(b) {
				return true
			}
		}
	}
	return false
}

func matchScore(track, candidate *Track) int {
	title := normalizedMusicText(track.Name)
	if title == "" || title != normalizedMusicText(candidate.Name) {
		return 0
	}
	score := 50
	if track.Artist != "" {
		if !artistsOverlap(track.Artist, candidate.Artist) {
			return 0
		}
		score += 35
	}
	if track.Duration > 0 && candidate.Duration > 0 {
		difference := track.Duration - candidate.Duration
		if difference < 0 {
			difference = -difference
		}
		if difference > max(7, track.Duration/25) {
			return 0
		}
		score += 20 - min(difference, 20)
	}
	if album := normalizedMusicText(track.Album); album != "" && album == normalizedMusicText(candidate.Album) {
		score += 10
	}
	if score < 65 {
		return 0
	}
	return score
}

func (a *App) matchOnline(parent context.Context, t *Track, platforms []string) *Track {
	if strings.TrimSpace(t.Name) == "" {
		return nil
	}
	key := fmt.Sprintf("%q:%q:%q:%d:%s", t.Name, t.Artist, t.Album, t.Duration, strings.Join(platforms, ","))
	a.matchMu.Lock()
	entry, ok := a.matchCache[key]
	a.matchMu.Unlock()
	if ok && time.Now().Before(entry.exp) {
		return entry.track
	}
	ctx, cancel := context.WithTimeout(parent, 6*time.Second)
	defer cancel()
	keyword := strings.TrimSpace(t.Name + " " + t.Artist)
	var best *Track
	score := 0
	for _, outcome := range searchPlatforms(ctx, platforms, keyword, 10) {
		for _, candidate := range outcome.tracks {
			if !validTrackID(candidate.Platform, candidate.PlatformID) {
				continue
			}
			if n := matchScore(t, candidate); n > score {
				best, score = candidate, n
			}
		}
	}
	if parent.Err() != nil {
		return nil
	}
	ttl := 2 * time.Minute
	if best != nil {
		ttl = time.Hour
	}
	a.matchMu.Lock()
	if len(a.matchCache) >= 1024 {
		for k, v := range a.matchCache {
			if time.Now().After(v.exp) || len(a.matchCache) >= 1024 {
				delete(a.matchCache, k)
			}
		}
	}
	a.matchCache[key] = matchEntry{best, time.Now().Add(ttl)}
	a.matchMu.Unlock()
	return best
}

func (a *App) lyricFor(parent context.Context, t *Track) string {
	if t.Mode == "online" && !validTrackID(t.Platform, t.PlatformID) {
		return ""
	}
	key := trackKey(t)
	if t.Mode == "local" {
		lrcPath := strings.TrimSuffix(t.LocalPath, filepath.Ext(t.LocalPath)) + ".lrc"
		if b, err := os.ReadFile(lrcPath); err == nil && len(b) > 0 {
			return strings.TrimPrefix(string(b), "\ufeff")
		}
	}
	var lrc, source string
	var updated int64
	if err := a.db.QueryRow(`SELECT lrc,source,updated_at FROM lyrics WHERE track_key=?`, key).Scan(&lrc, &source, &updated); err == nil && source != "local" {
		if lrc != "" {
			if !lrcTimeRe.MatchString(lrc) {
				if converted := yrcToLRC(lrc); converted != "" {
					return converted
				}
			}
			return lrc
		}
		if time.Since(time.Unix(updated, 0)) < 2*time.Minute {
			return lrc
		}
	}
	save := func(text, source string) string {
		a.db.Exec(`INSERT INTO lyrics(track_key,lrc,source,updated_at) VALUES(?,?,?,?) ON CONFLICT(track_key) DO UPDATE SET lrc=excluded.lrc,source=excluded.source,updated_at=excluded.updated_at`, key, text, source, time.Now().Unix())
		return text
	}
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	if t.Platform == "wy" {
		if text, err := neteaseLyric(ctx, t.PlatformID); err == nil {
			return save(text, "wy")
		}
	} else if matched := a.matchOnline(ctx, t, []string{"wy"}); matched != nil {
		if text, err := neteaseLyric(ctx, matched.PlatformID); err == nil {
			return save(text, "wy-match")
		}
	}
	if parent.Err() == nil {
		return save("", "unavailable")
	}
	return ""
}

var lrcTimeRe = regexp.MustCompile(`\[(\d+):(\d+)(?:[.:](\d+))?\]`)
var yrcLineRe = regexp.MustCompile(`^\[(\d+),\d+\](.*)$`)
var yrcWordRe = regexp.MustCompile(`\(\d+,\d+,\d+\)`)

func yrcToLRC(text string) string {
	var out strings.Builder
	for _, line := range strings.Split(text, "\n") {
		parts := yrcLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if parts == nil {
			continue
		}
		ms, err := strconv.ParseInt(parts[1], 10, 64)
		lineText := strings.TrimSpace(yrcWordRe.ReplaceAllString(parts[2], ""))
		if err == nil && lineText != "" {
			fmt.Fprintf(&out, "[%02d:%02d.%03d]%s\n", ms/60000, ms/1000%60, ms%1000, lineText)
		}
	}
	return out.String()
}

type LyricLine struct {
	Time float64 `json:"time"`
	Text string  `json:"text"`
}

func parseLRC(lrc string) []LyricLine {
	var lines []LyricLine
	for _, raw := range strings.Split(lrc, "\n") {
		matches := lrcTimeRe.FindAllStringSubmatch(raw, -1)
		if len(matches) == 0 {
			continue
		}
		text := strings.TrimSpace(lrcTimeRe.ReplaceAllString(raw, ""))
		for _, m := range matches {
			min, _ := parseFloat(m[1])
			sec, _ := parseFloat(m[2])
			ms := 0.0
			if m[3] != "" {
				ms, _ = strconv.ParseFloat("0."+m[3], 64)
			}
			lines = append(lines, LyricLine{Time: min*60 + sec + ms, Text: text})
		}
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].Time < lines[j].Time })
	return lines
}

func parseFloat(s string) (float64, error) {
	var f float64
	_, err := fmt.Sscanf(s, "%f", &f)
	return f, err
}
