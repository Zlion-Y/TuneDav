package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type discoveryItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Cover    string `json:"cover"`
	Platform string `json:"platform"`
	Kind     string `json:"kind"`
	Count    int    `json:"count,omitempty"`
}

type discoveryPage struct {
	Charts          []discoveryItem `json:"charts"`
	Recommendations []discoveryItem `json:"recommendations"`
	Unavailable     []string        `json:"unavailable"`
}

type discoveryFeed struct {
	items   []discoveryItem
	updated time.Time
}

type discoveryCache struct {
	mu      sync.Mutex
	feeds   [4]discoveryFeed
	refresh time.Time
	loading chan struct{}
}

func discoveryCover(raw string) string {
	raw = strings.ReplaceAll(raw, "{size}", "480")
	u, err := mediaURL(raw)
	if err != nil {
		return ""
	}
	if u.Scheme == "http" {
		u.Scheme = "https"
	}
	return u.String()
}

type kugouDiscoverPlaylist struct {
	ID    int64  `json:"specialid"`
	Name  string `json:"specialname"`
	Cover string `json:"imgurl"`
	Count int    `json:"songcount"`
}

type kugouDiscoverRank struct {
	ID    int64  `json:"rankid"`
	Name  string `json:"rankname"`
	Cover string `json:"imgurl"`
}

var discoveryFeedNames = []string{"网易云榜单", "酷狗榜单", "网易云推荐", "酷狗推荐"}

func fetchDiscoveryFeed(ctx context.Context, index int) ([]discoveryItem, error) {
	const maxPerFeed = 24
	items := make([]discoveryItem, 0, maxPerFeed)
	add := func(platform, kind string, id int64, name, cover string, count int) {
		name = stripHTML(name)
		if id > 0 && name != "" && len(items) < maxPerFeed {
			items = append(items, discoveryItem{strconv.FormatInt(id, 10), name, discoveryCover(cover), platform, kind, count})
		}
	}
	switch index {
	case 0, 2:
		type playlist struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			Cover   string `json:"coverImgUrl"`
			Picture string `json:"picUrl"`
			Count   int    `json:"trackCount"`
		}
		var payload struct {
			Code   int        `json:"code"`
			List   []playlist `json:"list"`
			Result []playlist `json:"result"`
		}
		endpoint := "https://music.163.com/api/toplist"
		kind := "rank"
		if index == 2 {
			endpoint = "https://music.163.com/api/personalized/playlist?limit=24"
			kind = "playlist"
		}
		if err := httpJSON(ctx, endpoint, map[string]string{"Referer": "https://music.163.com/"}, &payload); err != nil {
			return nil, err
		}
		if payload.Code != 200 {
			return nil, fmt.Errorf("网易云发现接口返回 %d", payload.Code)
		}
		for _, item := range append(payload.List, payload.Result...) {
			cover := item.Cover
			if cover == "" {
				cover = item.Picture
			}
			add("wy", kind, item.ID, item.Name, cover, item.Count)
		}
	case 1:
		var payload struct {
			Rank struct {
				List []kugouDiscoverRank `json:"list"`
			} `json:"rank"`
		}
		if err := httpJSON(ctx, "https://m.kugou.com/rank/list?json=true", nil, &payload); err != nil {
			return nil, err
		}
		for _, item := range payload.Rank.List {
			add("kg", "rank", item.ID, item.Name, item.Cover, 0)
		}
	case 3:
		var payload struct {
			Playlist struct {
				List struct {
					Info []kugouDiscoverPlaylist `json:"info"`
				} `json:"list"`
			} `json:"plist"`
		}
		if err := httpJSON(ctx, "https://m.kugou.com/plist/index?json=true", nil, &payload); err != nil {
			return nil, err
		}
		for _, item := range payload.Playlist.List.Info {
			add("kg", "playlist", item.ID, item.Name, item.Cover, item.Count)
		}
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("发现接口没有可用内容")
	}
	return items, nil
}

func (cache *discoveryCache) refreshFeeds() {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var updates [4][]discoveryItem
	var workers sync.WaitGroup
	for i := range updates {
		workers.Go(func() { updates[i], _ = fetchDiscoveryFeed(ctx, i) })
	}
	workers.Wait()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now()
	delay := 10 * time.Minute
	for i, items := range updates {
		if len(items) > 0 {
			cache.feeds[i] = discoveryFeed{items, now}
		} else {
			delay = time.Minute
		}
	}
	cache.refresh = now.Add(delay)
	close(cache.loading)
	cache.loading = nil
}

func (cache *discoveryCache) get(ctx context.Context) discoveryPage {
	cache.mu.Lock()
	if time.Now().After(cache.refresh) && cache.loading == nil {
		cache.loading = make(chan struct{})
		go cache.refreshFeeds()
	}
	wait := cache.loading
	cache.mu.Unlock()
	if wait != nil {
		select {
		case <-ctx.Done():
		case <-wait:
		}
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	page := discoveryPage{Charts: []discoveryItem{}, Recommendations: []discoveryItem{}, Unavailable: []string{}}
	interleave := func(left, right []discoveryItem) []discoveryItem {
		out := make([]discoveryItem, 0, len(left)+len(right))
		for i := range max(len(left), len(right)) {
			if i < len(left) {
				out = append(out, left[i])
			}
			if i < len(right) {
				out = append(out, right[i])
			}
		}
		return out
	}
	var lists [4][]discoveryItem
	for i, feed := range cache.feeds {
		if len(feed.items) == 0 || time.Since(feed.updated) > 24*time.Hour {
			page.Unavailable = append(page.Unavailable, discoveryFeedNames[i])
			continue
		}
		lists[i] = feed.items
	}
	page.Charts = interleave(lists[0], lists[1])
	page.Recommendations = interleave(lists[2], lists[3])
	return page
}

func (a *App) apiDiscovery(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	writeJSON(w, 200, a.discovery.get(r.Context()))
}

func discoveryPlaylistID(platform, kind, id string) string {
	if platformNames[platform] == "" || !numericID.MatchString(id) || (kind != "rank" && kind != "playlist") {
		return ""
	}
	if platform == "kg" && kind == "rank" {
		return "rank:" + id
	}
	return id
}

func (a *App) apiDiscoveryPlaylist(w http.ResponseWriter, r *http.Request) {
	if a.requireUser(w, r) == nil {
		return
	}
	platform, kind := r.PathValue("platform"), r.PathValue("kind")
	id := discoveryPlaylistID(platform, kind, r.PathValue("id"))
	if id == "" {
		writeErr(w, 400, "无效的榜单或歌单")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 55*time.Second)
	defer cancel()
	data, err := fetchPlaylist(ctx, platform, id)
	if err != nil {
		writeErr(w, 502, "暂时无法读取曲目："+err.Error())
		return
	}
	var saved int64
	_ = a.db.QueryRow(`SELECT id FROM playlists WHERE platform=? AND platform_id=? ORDER BY id LIMIT 1`, platform, id).Scan(&saved)
	writeJSON(w, 200, map[string]any{"name": data.Name, "cover": data.Cover, "count": data.Total, "tracks": data.Tracks, "saved_id": saved})
}

func kugouRanking(ctx context.Context, id string) (*PlaylistData, error) {
	data := &PlaylistData{Name: "酷狗榜单 " + id}
	var first struct {
		Info  kugouDiscoverRank `json:"info"`
		Songs struct {
			Total int         `json:"total"`
			List  []kugouSong `json:"list"`
		} `json:"songs"`
	}
	if err := httpJSON(ctx, "https://m.kugou.com/rank/info/"+id+"?json=true&page=1", nil, &first); err != nil {
		return nil, err
	}
	if name := stripHTML(first.Info.Name); name != "" {
		data.Name = name
	}
	data.Cover = discoveryCover(first.Info.Cover)
	data.Total = first.Songs.Total
	appendSongs := func(songs []kugouSong) {
		for _, song := range songs {
			if track := song.toTrack(len(data.Tracks)); track != nil {
				data.Tracks = append(data.Tracks, track)
			}
		}
	}
	if first.Songs.Total <= len(first.Songs.List) {
		appendSongs(first.Songs.List)
		if len(data.Tracks) == 0 {
			return nil, fmt.Errorf("酷狗榜单为空或不存在")
		}
		data.Total = max(data.Total, len(data.Tracks))
		return data, nil
	}
	// The public mobile page stops after five pages, even on the TOP500.
	// Keep the title/cover from that page and page through the full metadata API.
	const pageSize = 100
	for page := 1; page <= 40; page++ {
		var payload struct {
			Status int `json:"status"`
			Data   struct {
				Total int         `json:"total"`
				Info  []kugouSong `json:"info"`
			} `json:"data"`
		}
		u := fmt.Sprintf("https://mobileservice.kugou.com/api/v3/rank/song?rankid=%s&page=%d&pagesize=%d", id, page, pageSize)
		if err := httpJSON(ctx, u, nil, &payload); err != nil {
			return nil, err
		}
		if payload.Status != 1 {
			return nil, fmt.Errorf("酷狗榜单返回状态 %d", payload.Status)
		}
		if payload.Data.Total > 0 {
			data.Total = payload.Data.Total
		}
		appendSongs(payload.Data.Info)
		if len(payload.Data.Info) < pageSize || page*pageSize >= data.Total && data.Total > 0 {
			break
		}
		if page == 40 {
			return nil, fmt.Errorf("酷狗榜单超过导入上限")
		}
	}
	if len(data.Tracks) == 0 {
		return nil, fmt.Errorf("酷狗榜单为空或不存在")
	}
	data.Total = max(data.Total, len(data.Tracks))
	return data, nil
}
