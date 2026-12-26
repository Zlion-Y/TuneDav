package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// WebDAV 虚拟目录：
// /dav/ → 在线歌单(1) / 本地音乐(2) / 收藏(3)
// /dav/1/<playlistId>/歌曲文件    /dav/2/歌曲文件    /dav/3/歌曲文件
type davNode struct {
	href        string
	displayName string
	isDir       bool
	size        int64
	contentType string
	etag        string
	modified    time.Time
	duration    int
	track       *Track
	playlistID  int64
	section     string // root|online|local|fav|playlist
	sidecar     string // ""=音频/目录, "lrc"=歌词, "jpg"=单曲封面, "cover"=目录封面 cover.jpg
	coverURL    string // sidecar=cover 时的封面来源 URL（可空，用 track 封面）
}

func (a *App) davRootChildren() []*davNode {
	now := time.Now()
	return []*davNode{
		{href: "/dav/1/", displayName: "在线歌单", isDir: true, modified: now, section: "online"},
		{href: "/dav/2/", displayName: "本地音乐", isDir: true, modified: now, section: "local"},
		{href: "/dav/3/", displayName: "收藏", isDir: true, modified: now, section: "fav"},
	}
}

func trackFileName(t *Track, stem, quality string) string {
	ext := "mp3"
	if t.Mode == "local" && t.Ext != "" {
		ext = t.Ext
	} else if quality == "flac" || quality == "flac24bit" {
		ext = "flac"
	}
	return stem + "." + ext
}

func (a *App) trackNode(t *Track, dirHref, stem, quality string, enableTags bool) *davNode {
	size := t.Size
	ct := "audio/mpeg"
	if t.Mode == "online" {
		// A guessed length corrupts clients' sparse metadata cache offsets.
		size = -1
		if quality == "flac" || quality == "flac24bit" {
			ct = "audio/flac"
		}
	} else {
		ct = map[string]string{"mp3": "audio/mpeg", "flac": "audio/flac", "m4a": "audio/mp4",
			"ogg": "audio/ogg", "opus": "audio/opus", "wav": "audio/wav", "aac": "audio/aac"}[t.Ext]
		if ct == "" {
			ct = "application/octet-stream"
		}
	}
	if t.Mode == "online" {
		if link, ok := a.cachedLink(t, quality); ok {
			info := link.Media
			if enableTags {
				if canTagDAVMP3(info) || link.davFLAC != nil && link.davFLAC.header.Load() != nil {
					info = taggedMediaInfo(info)
				} else if isDAVFLAC(info) {
					info.Size = -1
				}
			}
			ct = info.ContentType
			if info.Size >= 0 {
				size = info.Size
			}
		}
	}
	name := trackFileName(t, stem, quality)
	href := dirHref + url.PathEscape(name)
	if t.Mode == "online" && enableTags {
		// Rebuild remote clients' metadata cache without changing the displayed file name.
		href += "?tags=3"
	}
	return &davNode{
		href:        href,
		displayName: name, isDir: false, size: size,
		contentType: ct, etag: fmt.Sprintf(`"%d-%s-%d"`, t.ID, quality, size),
		modified: time.Unix(1700000000, 0), track: t, duration: t.Duration,
	}
}

// ── 封面/歌词 sidecar ──
// 在线直链不带标签，不做自动匹配的客户端靠同名 .lrc/.jpg 和目录 cover.jpg 读封面歌词。
func (a *App) sidecarsEnabled() bool { return a.setting("dav_sidecars") != "0" }

// 批量查歌词缓存大小（PROPFIND 时不逐首触发网络匹配）
func (a *App) lyricCacheSizes() map[string]int64 {
	out := map[string]int64{}
	rows, err := a.db.Query(`SELECT track_key, LENGTH(CAST(lrc AS BLOB)) FROM lyrics WHERE lrc!=''`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int64
		if rows.Scan(&k, &n) == nil {
			out[k] = n
		}
	}
	return out
}

func (a *App) localCoverExists(t *Track) bool {
	cacheFile := filepath.Join(a.coverDir, strings.ReplaceAll(trackKey(t), ":", "_")+".jpg")
	if st, err := os.Stat(cacheFile); err == nil && st.Size() > 0 {
		return true
	}
	dir := filepath.Dir(t.LocalPath)
	base := strings.TrimSuffix(filepath.Base(t.LocalPath), filepath.Ext(t.LocalPath))
	for _, name := range []string{"cover.jpg", "cover.png", "folder.jpg", "album.jpg", base + ".jpg"} {
		if st, err := os.Stat(filepath.Join(dir, name)); err == nil && st.Size() > 0 {
			return true
		}
	}
	return false
}

// 一首歌的 sidecar 节点（同 basename 的 .lrc / .jpg）；拿不到的不列
func (a *App) trackSidecars(t *Track, dirHref, stem string, lyricSizes map[string]int64) []*davNode {
	modified := time.Unix(1700000000, 0)
	var out []*davNode
	// 歌词：在线曲乐观列出（GET 拿不到回 404）；本地曲有同名 .lrc 或缓存才列
	lrcSize, lrcOK := lyricSizes[trackKey(t)]
	if t.Mode == "online" {
		lrcOK = true
		if lrcSize == 0 {
			lrcSize = -1 // HEAD/GET 返回真实长度
		}
	} else if !lrcOK {
		lrcPath := strings.TrimSuffix(t.LocalPath, filepath.Ext(t.LocalPath)) + ".lrc"
		if st, err := os.Stat(lrcPath); err == nil && st.Size() > 0 {
			lrcOK, lrcSize = true, st.Size()
		}
	}
	if lrcOK {
		name := stem + ".lrc"
		out = append(out, &davNode{href: dirHref + url.PathEscape(name), displayName: name,
			size: lrcSize, contentType: "text/plain", etag: fmt.Sprintf(`"sc-%d-lrc"`, t.ID),
			modified: modified, track: t, sidecar: "lrc"})
	}
	// 封面：在线曲有封面 URL 才列；本地曲有缓存/同目录封面才列
	jpgOK := false
	var jpgSize int64 = -1 // 抓取后 HEAD/GET 返回真实长度
	if t.Mode == "online" {
		jpgOK = t.Cover != ""
	} else {
		jpgOK = a.localCoverExists(t)
	}
	if jpgOK {
		cacheFile := filepath.Join(a.coverDir, strings.ReplaceAll(trackKey(t), ":", "_")+".jpg")
		if st, err := os.Stat(cacheFile); err == nil && st.Size() > 0 {
			jpgSize = st.Size()
		}
		name := stem + ".jpg"
		out = append(out, &davNode{href: dirHref + url.PathEscape(name), displayName: name,
			size: jpgSize, contentType: "image/jpeg", etag: fmt.Sprintf(`"sc-%d-jpg"`, t.ID),
			modified: modified, track: t, sidecar: "jpg"})
	}
	return out
}

func (a *App) dirCoverNode(dirHref, coverURL string, fallback *Track) *davNode {
	if !a.sidecarsEnabled() || (coverURL == "" && fallback == nil) {
		return nil
	}
	return &davNode{href: dirHref + "cover.jpg", displayName: "cover.jpg", size: -1,
		contentType: "image/jpeg", etag: `"sc-dir-cover"`, modified: time.Unix(1700000000, 0),
		track: fallback, sidecar: "cover", coverURL: coverURL}
}

// 目录子节点：cover.jpg + 每首音频及其 sidecar
func (a *App) davChildren(tracks []*Track, dirHref, dirCoverURL, quality string) []*davNode {
	var children []*davNode
	if a.sidecarsEnabled() {
		var fallback *Track
		for _, t := range tracks {
			if (t.Mode == "online" && t.Cover != "") || (t.Mode == "local" && a.localCoverExists(t)) {
				fallback = t
				break
			}
		}
		if cn := a.dirCoverNode(dirHref, dirCoverURL, fallback); cn != nil {
			children = append(children, cn)
		}
	}
	sidecars := a.sidecarsEnabled()
	var lyricSizes map[string]int64
	if sidecars {
		lyricSizes = a.lyricCacheSizes()
	}
	names := buildDAVNameIndex(tracks)
	enableTags := !a.settingBool("dav_redirect")
	for _, t := range tracks {
		stem, ok := names.byID[t.ID]
		if !ok {
			continue
		}
		children = append(children, a.trackNode(t, dirHref, stem, quality, enableTags))
		if sidecars {
			children = append(children, a.trackSidecars(t, dirHref, stem, lyricSizes)...)
		}
	}
	return children
}

// 按路径段后缀判定 sidecar 类型；"" 表示音频
func sidecarKind(seg string) string {
	lower := strings.ToLower(seg)
	if strings.HasSuffix(lower, ".lrc") {
		return "lrc"
	}
	if strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") || strings.HasSuffix(lower, ".png") {
		return "jpg"
	}
	return ""
}

// 文件段 → 音频或 sidecar 节点
func (a *App) fileNode(t *Track, dirHref, stem, seg string) (*davNode, bool) {
	if t.Mode == "online" && !validTrackID(t.Platform, t.PlatformID) {
		return nil, false
	}
	quality := a.trackQuality(t, "")
	kind := sidecarKind(seg)
	if kind == "" {
		return a.trackNode(t, dirHref, stem, quality, !a.settingBool("dav_redirect")), true
	}
	if !a.sidecarsEnabled() {
		return nil, false
	}
	var size int64
	cache := map[string]int64{}
	if a.db.QueryRow(`SELECT LENGTH(CAST(lrc AS BLOB)) FROM lyrics WHERE track_key=? AND lrc!=''`, trackKey(t)).Scan(&size) == nil {
		cache[trackKey(t)] = size
	}
	for _, n := range a.trackSidecars(t, dirHref, stem, cache) {
		if n.sidecar == kind {
			return n, true
		}
	}

	// 列表里没列但直接访问：在线曲仍尝试（GET 拿不到回 404），本地曲不伪造
	if t.Mode == "online" && (kind == "lrc" || t.Cover != "") {
		name := stem + "." + kind
		ct := "text/plain"
		if kind == "jpg" {
			ct = "image/jpeg"
		}
		return &davNode{href: dirHref + url.PathEscape(name), displayName: name, size: -1,
			contentType: ct, etag: fmt.Sprintf(`"sc-%d-%s"`, t.ID, kind),
			modified: time.Unix(1700000000, 0), track: t, sidecar: kind}, true
	}
	return nil, false
}

// 解析路径 → 节点 + 子节点
func (a *App) davResolve(p string, includeChildren bool) (*davNode, []*davNode, bool) {
	p = "/" + strings.Trim(p, "/")
	if p == "/dav" {
		node := &davNode{href: "/dav/", displayName: "dav", isDir: true, modified: time.Now(), section: "root"}
		if includeChildren {
			return node, a.davRootChildren(), true
		}
		return node, nil, true
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) < 2 || parts[0] != "dav" {
		return nil, nil, false
	}
	base := "/dav/" + parts[1] + "/"
	node := &davNode{href: base, isDir: true, modified: time.Now()}
	var loadTracks func() []*Track
	var cover, quality string
	var file string
	switch parts[1] {
	case "1":
		node.section, node.displayName = "online", "在线歌单"
		if len(parts) == 2 {
			if !includeChildren {
				return node, nil, true
			}
			rows, err := a.db.Query(`SELECT id,name,updated_at FROM playlists WHERE kind='online' AND platform IN ('wy','kg') ORDER BY id`)
			if err != nil {
				return node, nil, true
			}
			defer rows.Close()
			var children []*davNode
			for rows.Next() {
				var id, updated int64
				var name string
				if rows.Scan(&id, &name, &updated) == nil {
					children = append(children, &davNode{href: fmt.Sprintf("%s%d/", base, id), displayName: name, isDir: true, modified: time.Unix(max64(updated, 1700000000), 0), playlistID: id, section: "playlist"})
				}
			}
			return node, children, true
		}
		if len(parts) > 4 {
			return nil, nil, false
		}
		pid, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || pid <= 0 {
			return nil, nil, false
		}
		var updated int64
		if err := a.db.QueryRow(`SELECT name,cover,quality,updated_at FROM playlists WHERE id=? AND platform IN ('wy','kg')`, pid).Scan(&node.displayName, &cover, &quality, &updated); err != nil {
			return nil, nil, false
		}
		base += strconv.FormatInt(pid, 10) + "/"
		node.href, node.section, node.playlistID, node.modified = base, "playlist", pid, time.Unix(max64(updated, 1700000000), 0)
		if len(parts) == 4 {
			file = parts[3]
		}
		if file == "" && !includeChildren {
			return node, nil, true
		}
		loadTracks = func() []*Track { return a.playlistTracks(pid) }
	case "2", "3":
		if len(parts) > 3 {
			return nil, nil, false
		}
		node.section, node.displayName = "local", "本地音乐"
		if parts[1] == "3" {
			node.section, node.displayName = "fav", "收藏"
		}
		if len(parts) == 3 {
			file = parts[2]
		}
		if file == "" && !includeChildren {
			return node, nil, true
		}
		loadTracks = a.localTracks
		if node.section == "fav" {
			loadTracks = a.davFavoriteTracks
		}
	default:
		return nil, nil, false
	}
	if file == "" {
		if quality == "" {
			quality = a.setting("quality")
		}
		return node, a.davChildren(loadTracks(), base, cover, qualityDowngradeFrom(quality)[0]), true
	}
	if file == "cover.jpg" {
		var fallback *Track
		for _, t := range loadTracks() {
			if t.Mode == "online" && t.Cover != "" || t.Mode == "local" && a.localCoverExists(t) {
				fallback = t
				break
			}
		}
		n := a.dirCoverNode(base, cover, fallback)
		return n, nil, n != nil
	}
	names := a.davNamesFor(base, loadTracks)
	stem := strings.TrimSuffix(file, path.Ext(file))
	tid := names.byStem[strings.ToLower(stem)]
	if tid == 0 {
		// Accept URLs saved by clients before names stopped carrying an ID prefix.
		tid = parseTrackIDFromSegment(file)
	}
	if tid <= 0 || names.byID[tid] == "" || (sidecarKind(file) == "" && !audioExts[strings.ToLower(path.Ext(file))]) {
		return nil, nil, false
	}
	t, err := a.getTrack(tid)
	if err != nil || node.section == "playlist" && t.PlaylistID != node.playlistID ||
		node.section == "local" && t.Mode != "local" || node.section == "fav" && !t.Fav {
		return nil, nil, false
	}
	n, ok := a.fileNode(t, base, names.byID[tid], file)
	return n, nil, ok
}

func (a *App) davFavoriteTracks() []*Track {
	rows, err := a.db.Query(`SELECT ` + trackCols + ` FROM tracks WHERE fav=1 ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var tracks []*Track
	for rows.Next() {
		if t, err := scanTrack(rows); err == nil {
			tracks = append(tracks, t)
		}
	}
	return tracks
}

func parseTrackIDFromSegment(seg string) int64 {
	if i := strings.Index(seg, "-"); i > 0 {
		id, _ := strconv.ParseInt(seg[:i], 10, 64)
		return id
	}
	return 0
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func xmlEscape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (n *davNode) propXML(requested map[xml.Name]bool, propnameOnly bool) string {
	// requested=nil 表示 allprop
	all := requested == nil
	var props, missing strings.Builder
	add := func(name, inner string) {
		if propnameOnly {
			if all || requested[xml.Name{Space: "DAV:", Local: name}] {
				props.WriteString("<D:" + name + "/>")
			}
			return
		}
		if all || requested[xml.Name{Space: "DAV:", Local: name}] {
			props.WriteString("<D:" + name + ">" + inner + "</D:" + name + ">")
		}
	}
	add("displayname", xmlEscape(n.displayName))
	if n.isDir {
		add("resourcetype", "<D:collection/>")
		add("getcontenttype", "httpd/unix-directory")
		add("quota-available-bytes", "107374182400")
		add("quota-used-bytes", "0")
	} else {
		add("resourcetype", "")
		if n.size >= 0 {
			add("getcontentlength", strconv.FormatInt(n.size, 10))
		}
		add("getcontenttype", n.contentType)
		add("getetag", xmlEscape(n.etag))
	}
	add("getlastmodified", n.modified.UTC().Format(http.TimeFormat))
	add("creationdate", n.modified.UTC().Format("2006-01-02T15:04:05Z"))
	if n.duration > 0 {
		add("getcontentduration", strconv.Itoa(n.duration))
		add("duration", strconv.Itoa(n.duration))
	}
	add("supportedlock", `<D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>`)
	add("lockdiscovery", "")
	if !all && !propnameOnly {
		known := map[string]bool{"displayname": true, "resourcetype": true, "getcontentlength": true,
			"getcontenttype": true, "getetag": true, "getlastmodified": true, "creationdate": true,
			"getcontentduration": true, "duration": true, "supportedlock": true, "lockdiscovery": true,
			"quota-available-bytes": true, "quota-used-bytes": true}
		for name := range requested {
			if name.Space == "DAV:" && known[name.Local] {
				if name.Local == "getcontentlength" && !n.isDir && n.size < 0 {
					missing.WriteString("<D:getcontentlength/>")
				}
				continue
			}
			if element, err := xml.Marshal(struct{ XMLName xml.Name }{name}); err == nil {
				missing.Write(element)
			}
		}
	}
	out := "<D:response><D:href>" + xmlEscape(n.href) + "</D:href>" +
		"<D:propstat><D:prop>" + props.String() + "</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>"
	if missing.Len() > 0 {
		out += "<D:propstat><D:prop>" + missing.String() + "</D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>"
	}
	return out + "</D:response>"
}

func parsePropfindBody(body []byte) (map[xml.Name]bool, bool, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, false, nil
	}
	var request struct {
		XMLName  xml.Name  `xml:"DAV: propfind"`
		PropName *struct{} `xml:"DAV: propname"`
		Prop     *struct {
			Items []struct{ XMLName xml.Name } `xml:",any"`
		} `xml:"DAV: prop"`
	}
	if err := xml.Unmarshal(body, &request); err != nil {
		return nil, false, err
	}
	if request.Prop == nil {
		return nil, request.PropName != nil, nil
	}
	requested := make(map[xml.Name]bool, len(request.Prop.Items))
	for _, p := range request.Prop.Items {
		requested[p.XMLName] = true
	}
	return requested, false, nil
}

func (a *App) handleWebDAV(w http.ResponseWriter, r *http.Request) {
	ip := a.clientIP(r)
	if !a.ipAllowed(ip) {
		http.Error(w, "403 Forbidden", http.StatusForbidden)
		return
	}
	user := a.davAuth(r)
	if user == nil {
		write401(w)
		return
	}
	p := r.URL.Path
	switch r.Method {
	case "OPTIONS":
		w.Header().Set("DAV", "1, 2")
		w.Header().Set("MS-Author-Via", "DAV")
		w.Header().Set("Allow", "OPTIONS, PROPFIND, GET, HEAD, PUT, MKCOL, DELETE, MOVE, COPY, LOCK, UNLOCK, PROPPATCH")
		w.WriteHeader(200)
	case "PROPFIND":
		if !a.limiter.allow("dav:"+ip, 600) {
			http.Error(w, "429 Too Many Requests", http.StatusTooManyRequests)
			return
		}
		a.davPropfind(w, r, p)
	case "GET", "HEAD":
		a.davGet(w, r, p, user)
	case "LOCK":
		body := `<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock>` +
			`<D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope><D:depth>infinity</D:depth>` +
			`<D:timeout>Second-3600</D:timeout><D:locktoken><D:href>opaquelocktoken:` + randToken(16) + `</D:href></D:locktoken>` +
			`<D:lockroot><D:href>` + xmlEscape(p) + `</D:href></D:lockroot></D:activelock></D:lockdiscovery></D:prop>`
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		io.WriteString(w, body)
	case "UNLOCK":
		w.WriteHeader(204)
	case "PROPPATCH":
		body := `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>` +
			xmlEscape(p) + `</D:href><D:propstat><D:prop/><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(207)
		io.WriteString(w, body)
	case "PUT", "MKCOL", "DELETE", "MOVE", "COPY":
		a.davWrite(w, r, p, user)
	default:
		http.Error(w, "405 Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) davPropfind(w http.ResponseWriter, r *http.Request, p string) {
	depth := strings.ToLower(strings.TrimSpace(r.Header.Get("Depth")))
	if depth != "" && depth != "0" && depth != "1" && depth != "infinity" {
		http.Error(w, "无效的 Depth", 400)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "无法读取 PROPFIND 内容", 400)
		return
	}
	requested, propnameOnly, err := parsePropfindBody(body)
	if err != nil {
		http.Error(w, "无效的 PROPFIND XML", 400)
		return
	}
	node, children, ok := a.davResolve(p, depth != "0")
	if !ok {
		http.NotFound(w, r)
		return
	}
	var nodes []*davNode
	nodes = append(nodes, node)
	switch depth {
	case "0":
		// 只自身
	case "1":
		nodes = append(nodes, children...)
	default: // infinity 或无头
		nodes = append(nodes, a.davRecursive(node, children, 20000)...)
	}
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n")
	sb.WriteString(`<D:multistatus xmlns:D="DAV:">`)
	for _, n := range nodes {
		sb.WriteString(n.propXML(requested, propnameOnly))
	}
	sb.WriteString(`</D:multistatus>`)
	out := sb.String()
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("DAV", "1, 2")
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(207)
	io.WriteString(w, out)
}

func (a *App) davRecursive(node *davNode, children []*davNode, limit int) []*davNode {
	var out []*davNode
	var walk func(nodes []*davNode)
	walk = func(nodes []*davNode) {
		for _, n := range nodes {
			if len(out) >= limit {
				return
			}
			out = append(out, n)
			if n.isDir {
				_, sub, ok := a.davResolve(strings.TrimSuffix(n.href, "/"), true)
				if ok {
					walk(sub)
				}
			}
		}
	}
	walk(children)
	return out
}

func (a *App) davGet(w http.ResponseWriter, r *http.Request, p string, user *User) {
	node, _, ok := a.davResolve(p, false)
	if !ok {
		http.Error(w, "404 Not Found", http.StatusNotFound)
		return
	}
	if node.isDir {
		if r.Method == "HEAD" {
			w.Header().Set("Content-Type", "httpd/unix-directory")
			w.WriteHeader(200)
			return
		}
		http.Error(w, "405 Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if node.sidecar != "" {
		a.davGetSidecar(w, r, node)
		return
	}
	t := node.track
	if t.Mode == "local" {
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
		w.Header().Set("Content-Type", node.contentType)
		w.Header().Set("ETag", node.etag)
		setDurationHeader(w.Header(), t.Duration)
		http.ServeContent(w, r, path.Base(t.LocalPath), info.ModTime(), f)
		return
	}
	if !a.limiter.allow("dav-stream:"+a.clientIP(r), 360) {
		http.Error(w, "请求太频繁", 429)
		return
	}
	a.serveOnline(w, r, t, a.trackQuality(t, ""), a.settingBool("dav_redirect"), true)

}

// 封面统一转 JPEG（平台图常是 PNG，.jpg 里装 PNG 部分客户端不认；转完也小很多）
func normalizeCover(b []byte) ([]byte, string) {
	ct := http.DetectContentType(b)
	if ct == "image/jpeg" {
		return b, ct
	}
	if ct != "image/png" {
		return b, ct
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return b, ct
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		return b, ct
	}
	return buf.Bytes(), "image/jpeg"
}

// sidecar 内容输出：封面服务端抓取缓存后输出，歌词走在线/匹配缓存；拿不到 404 不报错
func (a *App) davGetSidecar(w http.ResponseWriter, r *http.Request, node *davNode) {
	data, ct := a.davSidecarData(r.Context(), node)
	if len(data) == 0 {
		http.NotFound(w, r)
		return
	}
	sum := sha256.Sum256(data)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("Content-Type", ct)
	w.Header().Set("ETag", etag)
	w.Header().Set("Accept-Ranges", "bytes")
	// ServeContent 处理 Range/条件请求；HEAD 由 net/http 自动抑制 body
	http.ServeContent(w, r, node.displayName, node.modified, bytes.NewReader(data))
}

func (a *App) davSidecarData(ctx context.Context, node *davNode) ([]byte, string) {
	if node.sidecar != "lrc" {
		return a.coverBytes(node)
	}
	if node.track != nil {
		if text := a.lyricFor(ctx, node.track); strings.TrimSpace(text) != "" {
			return []byte(text), "text/plain; charset=utf-8"
		}
	}
	return nil, ""
}

// 封面字节：本地/缓存直接读，在线 URL 服务端抓取并缓存落盘
func (a *App) coverBytes(node *davNode) ([]byte, string) {
	if node.coverURL != "" {
		sum := sha256.Sum256([]byte(node.coverURL))
		cacheFile := filepath.Join(a.coverDir, "davcover_"+hex.EncodeToString(sum[:8])+".jpg")
		if b, err := os.ReadFile(cacheFile); err == nil && len(b) > 0 {
			return normalizeCover(b)
		}
		b := downloadBytes(node.coverURL)
		if len(b) == 0 || !strings.HasPrefix(http.DetectContentType(b), "image/") {
			// 歌单封面抓不到时退到首曲封面
			if node.track != nil {
				return a.trackCoverBytes(node.track)
			}
			return nil, ""
		}
		b, ct := normalizeCover(b)
		os.WriteFile(cacheFile, b, 0o644)
		return b, ct
	}
	if node.track != nil {
		return a.trackCoverBytes(node.track)
	}
	return nil, ""
}

func (a *App) trackCoverBytes(t *Track) ([]byte, string) {
	data, ct, redirect := a.coverFor(t)
	if len(data) > 0 {
		return normalizeCover(data)
	}
	_ = ct
	if redirect == "" {
		return nil, ""
	}
	b := downloadBytes(redirect)
	if len(b) == 0 || !strings.HasPrefix(http.DetectContentType(b), "image/") {
		return nil, ""
	}
	b, ct2 := normalizeCover(b)
	cacheFile := filepath.Join(a.coverDir, strings.ReplaceAll(trackKey(t), ":", "_")+".jpg")
	os.WriteFile(cacheFile, b, 0o644)
	return b, ct2
}

func (a *App) davWrite(w http.ResponseWriter, r *http.Request, p string, user *User) {
	// 默认只读；开启 dav_write 且账号有写权限时，允许对本地音乐文件 PUT/DELETE
	if !a.settingBool("dav_write") || user.Role == "read" {
		http.Error(w, "403 Forbidden (read-only)", http.StatusForbidden)
		return
	}
	node, _, ok := a.davResolve(p, false)
	switch r.Method {
	case "DELETE":
		if !ok || node.track == nil || node.sidecar != "" || node.track.Mode != "local" {
			http.Error(w, "403 Forbidden", http.StatusForbidden)
			return
		}
		os.Remove(node.track.LocalPath)
		a.db.Exec(`DELETE FROM tracks WHERE id=?`, node.track.ID)
		a.invalidateDAVNames()
		a.audit(a.clientIP(r), user.Username, "dav_delete", node.track.LocalPath)
		w.WriteHeader(204)
	case "PUT":
		// PUT 到 /dav/2/<文件名> 写入第一个本地目录
		var dir string
		if err := a.db.QueryRow(`SELECT path FROM local_dirs ORDER BY id LIMIT 1`).Scan(&dir); err != nil {
			http.Error(w, "403 没有配置本地目录", http.StatusForbidden)
			return
		}
		name := path.Base(p)
		if unesc, err := url.PathUnescape(name); err == nil {
			name = unesc
		}
		if !audioExts[strings.ToLower(path.Ext(name))] {
			http.Error(w, "403 只允许音频文件", http.StatusForbidden)
			return
		}
		f, err := os.Create(filepathJoin(dir, name))
		if err != nil {
			http.Error(w, "500", http.StatusInternalServerError)
			return
		}
		io.Copy(f, r.Body)
		f.Close()
		a.audit(a.clientIP(r), user.Username, "dav_put", name)
		w.WriteHeader(201)
	default:
		http.Error(w, "403 Forbidden", http.StatusForbidden)
	}
}

func filepathJoin(dir, name string) string {
	return dir + string(os.PathSeparator) + name
}
