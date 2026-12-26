package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Source struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	URL        string   `json:"url"`
	Subscribe  bool     `json:"subscribe"`
	Enabled    bool     `json:"enabled"`
	SortOrder  int      `json:"sort_order"`
	Platforms  []string `json:"platforms"`
	Health     float64  `json:"health"`
	OKCount    int      `json:"ok_count"`
	FailCount  int      `json:"fail_count"`
	AvgMS      int      `json:"avg_ms"`
	LastError  string   `json:"last_error"`
	LastCheck  int64    `json:"last_check"`
	ScriptSize int      `json:"script_size"`
}

func (a *App) listSources() []*Source {
	rows, err := a.db.Query(`SELECT id,name,url,subscribe,enabled,sort_order,platforms,health,ok_count,fail_count,avg_ms,last_error,last_check,length(script) FROM sources ORDER BY sort_order,id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []*Source{}
	for rows.Next() {
		s := &Source{}
		var sub, en int
		var plats string
		rows.Scan(&s.ID, &s.Name, &s.URL, &sub, &en, &s.SortOrder, &plats, &s.Health,
			&s.OKCount, &s.FailCount, &s.AvgMS, &s.LastError, &s.LastCheck, &s.ScriptSize)
		s.Subscribe = sub == 1
		s.Enabled = en == 1
		for _, platform := range strings.Split(plats, ",") {
			if platformNames[platform] != "" {
				s.Platforms = append(s.Platforms, platform)
			}
		}
		out = append(out, s)
	}
	return out
}

func parseScriptMeta(script string) (name string) {
	// 洛雪脚本头注释 @name
	for _, line := range strings.Split(script[:min(len(script), 3000)], "\n") {
		line = strings.TrimSpace(strings.Trim(line, "/* "))
		if strings.HasPrefix(line, "@name") {
			return strings.TrimSpace(strings.TrimPrefix(line, "@name"))
		}
	}
	return ""
}

func (a *App) importSource(name, script, rawURL string, subscribe bool) (*Source, error) {
	if len(script) < 50 {
		return nil, fmt.Errorf("脚本内容太短，不像洛雪音源")
	}
	if name == "" {
		name = parseScriptMeta(script)
	}
	if name == "" {
		name = "未命名音源"
	}
	// 先试加载校验
	rt := newSourceRuntime(0, name, script)
	stored := false
	defer func() {
		if !stored {
			rt.close()
		}
	}()
	if rt.initErr != nil {
		return nil, fmt.Errorf("脚本加载失败: %v", rt.initErr)
	}
	if !rt.ready {
		return nil, fmt.Errorf("脚本没有注册 request 处理器，不是有效的洛雪音源")
	}
	plats := supportedSourcePlatforms(rt)
	if len(plats) == 0 {
		return nil, fmt.Errorf("脚本未声明网易云或酷狗音源")
	}
	var maxOrder int
	a.db.QueryRow(`SELECT COALESCE(MAX(sort_order),0) FROM sources`).Scan(&maxOrder)
	sub := 0
	if subscribe {
		sub = 1
	}
	res, err := a.db.Exec(`INSERT INTO sources(name,script,url,subscribe,enabled,sort_order,platforms,created_at)
		VALUES(?,?,?,?,1,?,?,?)`, name, script, rawURL, sub, maxOrder+1, strings.Join(plats, ","), time.Now().Unix())
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	rt.id = id
	a.mu.Lock()
	a.sources[id] = rt
	a.mu.Unlock()
	stored = true
	a.clearLinks()
	return &Source{ID: id, Name: name, URL: rawURL, Subscribe: subscribe, Enabled: true,
		SortOrder: maxOrder + 1, Platforms: plats, Health: 50}, nil
}

func fetchScriptURL(rawURL string) (string, error) {
	u, err := mediaURL(rawURL)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", browserUA)
	resp, err := publicMediaClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("拉取脚本 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if len(data) > 4<<20 {
		return "", fmt.Errorf("脚本超过 4 MiB")
	}
	return string(data), err
}

func supportedSourcePlatforms(rt *SourceRuntime) []string {
	var platforms []string
	for _, platform := range searchPlatformOrder {
		if _, ok := rt.platforms[platform]; ok {
			platforms = append(platforms, platform)
		}
	}
	return platforms
}

type runtimeLoad struct {
	done    chan struct{}
	runtime *SourceRuntime
	err     error
}

func (a *App) sourceRuntime(ctx context.Context, id int64) (*SourceRuntime, error) {
	a.mu.Lock()
	if rt := a.sources[id]; rt != nil {
		a.mu.Unlock()
		return rt, rt.initErr
	}
	load := a.sourceLoads[id]
	if load == nil {
		load = &runtimeLoad{done: make(chan struct{})}
		a.sourceLoads[id] = load
		go a.loadRuntime(id, load)
	}
	a.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-load.done:
		return load.runtime, load.err
	}
}

func (a *App) loadRuntime(id int64, load *runtimeLoad) {
	defer close(load.done)
	var name, script string
	if err := a.db.QueryRow(`SELECT name,script FROM sources WHERE id=?`, id).Scan(&name, &script); err != nil {
		load.err = err
	} else {
		load.runtime = newSourceRuntime(id, name, script)
		load.err = load.runtime.initErr
		if !load.runtime.ready && load.err == nil {
			load.err = errors.New("音源未就绪")
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sourceLoads[id] != load {
		load.err = errors.New("音源已修改")
		if load.runtime != nil {
			load.runtime.close()
		}
		return
	}
	delete(a.sourceLoads, id)
	if load.err == nil {
		a.sources[id] = load.runtime
	} else if load.runtime != nil {
		load.runtime.close()
	}
}

func (a *App) dropRuntime(id int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if rt := a.sources[id]; rt != nil {
		rt.close()
	}
	delete(a.sources, id)
	delete(a.sourceLoads, id)
}

// 记录一次解析成败，更新健康分
func (a *App) recordSourceResult(id int64, ok bool, ms int64, errMsg string) {
	if id <= 0 {
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	var okc, failc, avg int
	if err := tx.QueryRow(`SELECT ok_count,fail_count,avg_ms FROM sources WHERE id=?`, id).Scan(&okc, &failc, &avg); err != nil {
		return
	}
	if ok {
		okc++
		if avg == 0 {
			avg = int(ms)
		} else {
			avg = int(float64(avg)*0.8 + float64(ms)*0.2)
		}
	} else {
		failc++
	}
	health := calcHealth(okc, failc, avg, ok)
	if ok {
		errMsg = ""
	}
	if len(errMsg) > 300 {
		errMsg = errMsg[:300]
	}
	if _, err := tx.Exec(`UPDATE sources SET ok_count=?,fail_count=?,avg_ms=?,health=?,last_error=? WHERE id=?`, okc, failc, avg, health, errMsg, id); err == nil {
		_ = tx.Commit()
	}
}

func calcHealth(okc, failc, avgMS int, lastOK bool) float64 {
	total := okc + failc
	if total == 0 {
		return 50
	}
	rate := float64(okc) / float64(total)
	score := rate * 80
	// 延迟分：500ms 内满分 20，5 秒以上 0
	if avgMS > 0 {
		lat := 20 - float64(avgMS-500)/4500*20
		if lat < 0 {
			lat = 0
		}
		if lat > 20 {
			lat = 20
		}
		score += lat
	} else {
		score += 10
	}
	if !lastOK {
		score -= 5
	}
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	return score
}

// 按当前排序模式返回可用音源（已启用且声明了该平台）
func (a *App) orderedSources(platform string) []*Source {
	all := a.listSources()
	var out []*Source
	for _, s := range all {
		if !s.Enabled {
			continue
		}
		for _, p := range s.Platforms {
			if p == platform {
				out = append(out, s)
				break
			}
		}
	}
	if a.setting("sort_mode") == "auto" {
		sort.SliceStable(out, func(i, j int) bool { return out[i].Health > out[j].Health })
	}
	// 手动模式 listSources 已按 sort_order 排
	return out
}

var errSourcePosition = errors.New("目标位置超出音源列表")

func (a *App) moveSource(ctx context.Context, id int64, direction, position int) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM sources ORDER BY sort_order,id`)
	if err != nil {
		return err
	}
	var ids []int64
	from := -1
	for rows.Next() {
		var current int64
		if err := rows.Scan(&current); err != nil {
			rows.Close()
			return err
		}
		if current == id {
			from = len(ids)
		}
		ids = append(ids, current)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if from < 0 {
		return sql.ErrNoRows
	}
	if position > 0 {
		to := position - 1
		if to >= len(ids) {
			return errSourcePosition
		}
		if to < from {
			copy(ids[to+1:from+1], ids[to:from])
		} else {
			copy(ids[from:to], ids[from+1:to+1])
		}
		ids[to] = id
	} else if direction >= -from && direction < len(ids)-from {
		to := from + direction
		ids[from], ids[to] = ids[to], ids[from]
	} else {
		return errSourcePosition
	}
	for i, sourceID := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE sources SET sort_order=? WHERE id=? AND sort_order<>?`, i+1, sourceID, i+1); err != nil {
			return err
		}
	}
	return tx.Commit()
}

var qualityChain = []string{"flac24bit", "flac", "320k", "128k"}

func qualityDowngradeFrom(q string) []string {
	idx := 2 // 默认 320k
	for i, x := range qualityChain {
		if x == q {
			idx = i
		}
	}
	return qualityChain[idx:]
}

func buildMusicInfo(t *Track) map[string]any {
	extra := t.extraMap()
	types := make([]any, 0, len(qualityChain))
	details := make(map[string]any, len(qualityChain))
	for _, quality := range qualityChain {
		typ := map[string]any{"type": quality}
		if t.Platform == "kg" {
			hash := t.PlatformID
			if quality == "320k" {
				if h, _ := extra["hash320"].(string); validTrackID("kg", h) {
					hash = h
				}
			}
			if quality == "flac" || quality == "flac24bit" {
				if h, _ := extra["hashFLAC"].(string); validTrackID("kg", h) {
					hash = h
				}
			}
			typ["hash"] = hash
		}
		types = append(types, typ)
		details[quality] = typ
	}
	info := map[string]any{
		"name": t.Name, "singer": t.Artist, "source": t.Platform,
		"songmid": t.PlatformID, "albumName": t.Album, "img": t.Cover,
		"interval": fmtDur(t.Duration), "types": types, "_types": details,
	}
	for _, key := range []string{"albumId", "audioId"} {
		if value, ok := extra[key]; ok {
			info[key] = value
		}
	}
	if t.Platform == "kg" {
		info["hash"] = t.PlatformID
	}
	return info
}

type resolveResult struct {
	URL      string    `json:"url"`
	Quality  string    `json:"quality"`
	Source   string    `json:"source"`
	Cached   bool      `json:"cached"`
	SourceID int64     `json:"-"`
	Media    mediaInfo `json:"-"`
	davFLAC  *davFLACState
}

type resolveKey struct {
	platform, id, quality string
	skip                  int64
	revision              uint64
}
type cacheEntry struct {
	result resolveResult
	exp    time.Time
}
type resolveCall struct {
	done   chan struct{}
	result *resolveResult
	err    error
}

func (a *App) trackQuality(t *Track, want string) string {
	if want == "" && t.PlaylistID > 0 {
		_ = a.db.QueryRow(`SELECT quality FROM playlists WHERE id=?`, t.PlaylistID).Scan(&want)
	}
	if want == "" {
		want = a.setting("quality")
	}
	return qualityDowngradeFrom(want)[0]
}

func (a *App) clearLinks() {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	clear(a.cache)
	a.sourceRevision++
}

func (a *App) invalidateLink(t *Track, quality, failedURL string) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	key := resolveKey{t.Platform, normalizedTrackID(t), quality, 0, a.sourceRevision}
	if e, ok := a.cache[key]; ok && e.result.URL == failedURL {
		delete(a.cache, key)
	}
}

func normalizedTrackID(t *Track) string {
	if t.Platform == "kg" {
		return strings.ToUpper(t.PlatformID)
	}
	return t.PlatformID
}

func (a *App) cachedLink(t *Track, quality string) (resolveResult, bool) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	key := resolveKey{t.Platform, normalizedTrackID(t), quality, 0, a.sourceRevision}
	e, ok := a.cache[key]
	if !ok || time.Now().After(e.exp) {
		return resolveResult{}, false
	}
	e.result.Cached = true
	return e.result, true
}

func (a *App) resolveTrack(ctx context.Context, t *Track, wantQuality string, skip int64) (*resolveResult, error) {
	if t.Mode != "online" || !validTrackID(t.Platform, t.PlatformID) {
		return nil, errors.New("无效的网易云或酷狗曲目")
	}
	quality := qualityDowngradeFrom(wantQuality)[0]
	a.cacheMu.Lock()
	base := resolveKey{t.Platform, normalizedTrackID(t), quality, 0, a.sourceRevision}
	if e, ok := a.cache[base]; ok && time.Now().Before(e.exp) && (skip == 0 || e.result.SourceID != skip) {
		a.cacheMu.Unlock()
		e.result.Cached = true
		return &e.result, nil
	}
	key := base
	key.skip = skip
	call := a.inflight[key]
	if call == nil {
		if len(a.inflight) >= 64 {
			a.cacheMu.Unlock()
			return nil, errors.New("在线解析繁忙，请稍后重试")
		}
		call = &resolveCall{done: make(chan struct{})}
		a.inflight[key] = call
		go a.resolveShared(key, base, call, *t)
	}
	a.cacheMu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		copy := *call.result
		return &copy, nil
	}
}

func (a *App) resolveShared(key, base resolveKey, call *resolveCall, t Track) {
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
	defer cancel()
	call.result, call.err = a.resolveUncached(ctx, &t, key.quality, key.skip)
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	delete(a.inflight, key)
	if call.err == nil && a.sourceRevision == base.revision {
		now := time.Now()
		for k, value := range a.cache {
			if now.After(value.exp) || len(a.cache) >= 2048 {
				delete(a.cache, k)
			}
		}
		exp := linkExpiry(call.result.URL, now)
		if exp.After(now) {
			a.cache[base] = cacheEntry{*call.result, exp}
		}
	}
	close(call.done)
}

func linkExpiry(rawURL string, now time.Time) time.Time {
	exp := now.Add(4 * time.Minute)
	u, err := mediaURL(rawURL)
	if err != nil {
		return now
	}
	for _, key := range []string{"expires", "Expires", "expire", "expiration", "exp"} {
		v := u.Query().Get(key)
		value, err := strconv.ParseInt(v, 10, 64)
		if err == nil && len(v) == 13 {
			value /= 1000
		}
		if err == nil && (len(v) == 10 || len(v) == 13) {
			if candidate := time.Unix(value, 0).Add(-15 * time.Second); candidate.Before(exp) {
				exp = candidate
			}
		}
	}
	return exp
}

func (a *App) resolveUncached(ctx context.Context, t *Track, quality string, skip int64) (*resolveResult, error) {
	sources := a.orderedSources(t.Platform)
	if len(sources) == 0 {
		return nil, fmt.Errorf("没有启用支持%s的音源，请在音源管理中启用", platformNames[t.Platform])
	}
	if skip != 0 && len(sources) > 1 {
		other := make([]*Source, 0, len(sources))
		for _, source := range sources {
			if source.ID != skip {
				other = append(other, source)
			}
		}
		sources = other
	}
	parallel := min(max(a.settingInt("concurrency", 3), 1), 6)
	if a.setting("resolve_mode") == "serial" {
		parallel = 1
	}
	timeout := time.Duration(min(max(a.settingInt("source_timeout", 8), 2), 12)) * time.Second
	qualities := qualityDowngradeFrom(quality)
	for i, q := range qualities {
		deadline, _ := ctx.Deadline()
		qualityCtx, cancel := context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(qualities)-i))
		for start := 0; start < len(sources) && qualityCtx.Err() == nil; start += parallel {
			batch := sources[start:min(start+parallel, len(sources))]
			if result := a.trySources(qualityCtx, batch, t, q, timeout); result != nil {
				cancel()
				return result, nil
			}
		}
		cancel()
	}
	if ctx.Err() != nil {
		return nil, errors.New("在线解析超时，请重试或切换音源")
	}
	return nil, fmt.Errorf("%s音源未返回可播放音频，详情见音源管理", platformNames[t.Platform])
}

func (a *App) trySources(parent context.Context, sources []*Source, t *Track, quality string, timeout time.Duration) *resolveResult {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	results := make(chan *resolveResult, len(sources))
	for _, source := range sources {
		go func() { results <- a.trySource(ctx, source, t, quality, timeout) }()
	}
	for range sources {
		select {
		case result := <-results:
			if result != nil {
				return result
			}
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

func (a *App) trySource(parent context.Context, s *Source, t *Track, quality string, timeout time.Duration) *resolveResult {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	select {
	case a.resolverSlots <- struct{}{}:
		defer func() { <-a.resolverSlots }()
	case <-ctx.Done():
		return nil
	}
	start := time.Now()
	result, err := a.sourceLink(ctx, s, t, quality)
	if parent.Err() == nil && !errors.Is(err, errSourceQuality) {
		message := ""
		if err != nil {
			message = err.Error()
		}
		a.recordSourceResult(s.ID, err == nil, time.Since(start).Milliseconds(), message)
	}
	return result
}

var errSourceQuality = errors.New("音源未声明该音质")

func (a *App) sourceLink(ctx context.Context, s *Source, t *Track, quality string) (*resolveResult, error) {
	rt, err := a.sourceRuntime(ctx, s.ID)
	if err != nil {
		return nil, errors.New("音源脚本初始化失败")
	}
	platform, ok := rt.platforms[t.Platform]
	if !ok {
		return nil, errSourceQuality
	}
	if declared, ok := platform["qualitys"].([]any); ok && len(declared) > 0 {
		supported := false
		for _, item := range declared {
			if q, ok := item.(string); ok && q == quality {
				supported = true
			}
		}
		if !supported {
			return nil, errSourceQuality
		}
	}
	info := map[string]any{"source": t.Platform, "type": quality, "quality": quality, "musicInfo": buildMusicInfo(t)}
	out, err := rt.invoke(ctx, "musicUrl", info)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("音源解析超时")
		}
		return nil, errors.New("音源脚本未能解析曲目")
	}
	raw, _ := out.(string)
	if response, ok := out.(map[string]any); ok && raw == "" {
		raw, _ = response["url"].(string)
	}
	u, err := mediaURL(raw)
	if err != nil {
		return nil, err
	}
	media, err := a.probeMedia(ctx, u.String())
	if err != nil {
		return nil, err
	}
	if (quality == "flac" || quality == "flac24bit") && !strings.HasSuffix(media.ContentType, "flac") {
		return nil, errors.New("音源返回的格式与无损音质不符")
	}
	result := &resolveResult{URL: u.String(), Quality: quality, Source: s.Name, SourceID: s.ID, Media: media}
	if isDAVFLAC(media) {
		result.davFLAC = &davFLACState{}
	}
	return result, nil
}

func (a *App) healthCheckSource(s *Source) {
	checked := false
	for _, platform := range s.Platforms {
		t, err := scanTrack(a.db.QueryRow(`SELECT `+trackCols+` FROM tracks WHERE platform=? AND mode='online' ORDER BY id LIMIT 1`, platform))
		if err != nil || !validTrackID(platform, t.PlatformID) {
			continue
		}
		checked = true
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		for _, quality := range qualityDowngradeFrom("320k") {
			if a.trySource(ctx, s, t, quality, 8*time.Second) != nil || ctx.Err() != nil {
				break
			}
		}
		cancel()
	}
	if checked {
		a.db.Exec(`UPDATE sources SET last_check=? WHERE id=?`, time.Now().Unix(), s.ID)
	}
}

func (a *App) healthCheckAll() {
	if !a.healthMu.TryLock() {
		return
	}
	defer a.healthMu.Unlock()
	a.checkEnabledSources()
}

func (a *App) checkEnabledSources() {
	for _, s := range a.listSources() {
		if s.Enabled {
			a.healthCheckSource(s)
		}
	}
}

func (a *App) updateSubscriptions() {
	rows, err := a.db.Query(`SELECT id,name,script,url FROM sources WHERE subscribe=1 AND url!=''`)
	if err != nil {
		return
	}
	type item struct {
		id           int64
		name, script string
		url          string
	}
	var items []item
	for rows.Next() {
		var it item
		rows.Scan(&it.id, &it.name, &it.script, &it.url)
		items = append(items, it)
	}
	rows.Close()
	for _, it := range items {
		newScript, err := fetchScriptURL(it.url)
		if err != nil || newScript == it.script {
			continue
		}
		rt := newSourceRuntime(it.id, it.name, newScript)
		if !rt.ready {
			rt.close()
			continue
		}
		plats := supportedSourcePlatforms(rt)
		if len(plats) == 0 {
			rt.close()
			continue
		}
		a.mu.Lock()
		result, err := a.db.Exec(`UPDATE sources SET script=?,platforms=? WHERE id=? AND script=?`, newScript, strings.Join(plats, ","), it.id, it.script)
		updated := false
		if err == nil {
			if count, _ := result.RowsAffected(); count == 1 {
				if previous := a.sources[it.id]; previous != nil {
					previous.close()
				}
				delete(a.sourceLoads, it.id)
				a.sources[it.id] = rt
				updated = true
			}
		}
		a.mu.Unlock()
		if !updated {
			rt.close()
			continue
		}
		a.clearLinks()

		a.audit("", "system", "source_update", it.name)
	}
}

func (a *App) backgroundJobs() {
	go func() {
		for {
			interval := a.settingInt("health_interval_min", 30)
			if interval < 5 {
				interval = 5
			}
			time.Sleep(time.Duration(interval) * time.Minute)
			a.healthCheckAll()
		}
	}()
	go func() {
		for {
			time.Sleep(24 * time.Hour)
			a.updateSubscriptions()
		}
	}()
}

// 预加载：后台预解析指定曲目
func (a *App) preloadTracks(tracks []*Track) {
	if !a.settingBool("preload") {
		return
	}
	for _, track := range tracks {
		if track == nil || track.Mode != "online" || !validTrackID(track.Platform, track.PlatformID) {
			continue
		}
		go func(t Track) {
			ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
			defer cancel()
			_, _ = a.resolveTrack(ctx, &t, a.trackQuality(&t, ""), 0)
		}(*track)
	}
}
