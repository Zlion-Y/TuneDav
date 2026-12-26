package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"

var platformHTTP = &http.Client{Timeout: 15 * time.Second}

func httpJSON(ctx context.Context, rawURL string, headers map[string]string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept", "*/*")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := platformHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, (8<<20)+1))
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("上游 HTTP %d", resp.StatusCode)
	}
	if len(data) > 8<<20 {
		return fmt.Errorf("上游响应过大")
	}
	// 酷狗部分接口用 <!--KG_TAG_RES_START--> 包裹 JSON
	if i := strings.Index(string(data), "{"); i > 0 {
		data = data[i:]
	}
	if i := strings.LastIndex(string(data), "}"); i >= 0 && i < len(data)-1 {
		data = data[:i+1]
	}
	d := json.NewDecoder(strings.NewReader(string(data)))
	d.UseNumber()
	return d.Decode(out)
}

type PlaylistData struct {
	Name   string
	Cover  string
	Tracks []*Track
	Total  int
}

func joinArtists(names []string) string { return strings.Join(names, " / ") }

// ── 网易云 ──
func neteasePlaylist(ctx context.Context, id string, limit int) (*PlaylistData, error) {
	var resp struct {
		Playlist struct {
			Name     string `json:"name"`
			Cover    string `json:"coverImgUrl"`
			Total    int    `json:"trackCount"`
			TrackIDs []struct {
				ID int64 `json:"id"`
			} `json:"trackIds"`
			Tracks []neteaseSong `json:"tracks"`
		} `json:"playlist"`
		Code int `json:"code"`
	}
	requested := limit
	if requested == 0 {
		requested = 100000
	}
	u := "https://music.163.com/api/v6/playlist/detail?id=" + url.QueryEscape(id) + "&n=" + strconv.Itoa(requested)
	if err := httpJSON(ctx, u, map[string]string{"Referer": "https://music.163.com/"}, &resp); err != nil {
		return nil, err
	}
	if resp.Code != 0 && resp.Code != 200 {
		return nil, fmt.Errorf("网易云返回状态 %d", resp.Code)
	}
	songs := resp.Playlist.Tracks
	trackIDs := resp.Playlist.TrackIDs
	if limit > 0 {
		trackIDs = trackIDs[:min(limit, len(trackIDs))]
		songs = songs[:min(limit, len(songs))]
	}
	if len(trackIDs) > len(songs) {
		known := make(map[int64]neteaseSong, len(songs))
		for _, song := range songs {
			known[song.ID] = song
		}
		ids := make([]string, 0)
		for _, t := range trackIDs {
			if _, ok := known[t.ID]; !ok {
				ids = append(ids, strconv.FormatInt(t.ID, 10))
			}
		}
		for i := 0; i < len(ids); i += 200 {
			var detail struct {
				Code  int           `json:"code"`
				Songs []neteaseSong `json:"songs"`
			}
			du := "https://music.163.com/api/song/detail?ids=" + url.QueryEscape("["+strings.Join(ids[i:min(i+200, len(ids))], ",")+"]")
			if err := httpJSON(ctx, du, map[string]string{"Referer": "https://music.163.com/"}, &detail); err != nil {
				return nil, err
			}
			if detail.Code != 0 && detail.Code != 200 {
				return nil, fmt.Errorf("网易云曲目详情状态 %d", detail.Code)
			}
			for _, song := range detail.Songs {
				known[song.ID] = song
			}
		}
		songs = nil
		for _, t := range trackIDs {
			if song, ok := known[t.ID]; ok {
				songs = append(songs, song)
			}
		}
	}
	pd := &PlaylistData{Name: resp.Playlist.Name, Cover: discoveryCover(resp.Playlist.Cover), Total: max(resp.Playlist.Total, len(resp.Playlist.TrackIDs), len(songs))}
	for i, s := range songs {
		pd.Tracks = append(pd.Tracks, s.toTrack(i))
	}
	if len(pd.Tracks) == 0 {
		return nil, fmt.Errorf("歌单为空或不存在")
	}
	return pd, nil
}

type neteaseArtist struct {
	Name string `json:"name"`
}

type neteaseAlbum struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	PicURL string `json:"picUrl"`
}

type neteaseSong struct {
	ID   int64           `json:"id"`
	Name string          `json:"name"`
	Dt   int             `json:"dt"`
	Ar   []neteaseArtist `json:"ar"`
	Al   neteaseAlbum    `json:"al"`

	// /api/song/detail uses the long field names for playlist backfill.
	Duration int             `json:"duration"`
	Artists  []neteaseArtist `json:"artists"`
	Album    neteaseAlbum    `json:"album"`
}

func (s *neteaseSong) toTrack(seq int) *Track {
	credits := s.Ar
	if len(credits) == 0 {
		credits = s.Artists
	}
	artists := make([]string, 0, len(credits))
	for _, a := range credits {
		artists = append(artists, a.Name)
	}
	album := s.Al
	if album == (neteaseAlbum{}) {
		album = s.Album
	}
	duration := s.Dt
	if duration <= 0 {
		duration = s.Duration
	}
	extra, _ := json.Marshal(map[string]any{"albumId": album.ID})
	return &Track{Seq: seq, Mode: "online", Name: s.Name, Artist: joinArtists(artists),
		Album: album.Name, Duration: duration / 1000, Platform: "wy",
		PlatformID: strconv.FormatInt(s.ID, 10), Cover: album.PicURL, Extra: extra}
}

func neteaseSearch(ctx context.Context, keyword string, limit int) ([]*Track, error) {
	var resp struct {
		Code   int `json:"code"`
		Result struct {
			Songs []neteaseSong `json:"songs"`
		} `json:"result"`
	}
	u := fmt.Sprintf("https://music.163.com/api/cloudsearch/pc?s=%s&type=1&limit=%d&offset=0",
		url.QueryEscape(keyword), limit)
	if err := httpJSON(ctx, u, map[string]string{"Referer": "https://music.163.com/"}, &resp); err != nil {
		return nil, err
	}
	if resp.Code != 0 && resp.Code != 200 {
		return nil, fmt.Errorf("网易云搜索状态 %d", resp.Code)
	}
	var out []*Track
	for i, s := range resp.Result.Songs {
		out = append(out, s.toTrack(i))
	}
	return out, nil
}

func neteaseLyric(ctx context.Context, id string) (string, error) {
	var resp struct {
		Lrc struct {
			Lyric string `json:"lyric"`
		} `json:"lrc"`
		Yrc struct {
			Lyric string `json:"lyric"`
		} `json:"yrc"`
	}
	u := "https://music.163.com/api/song/lyric?id=" + url.QueryEscape(id) + "&lv=1&yv=1"
	if err := httpJSON(ctx, u, map[string]string{"Referer": "https://music.163.com/"}, &resp); err != nil {
		return "", err
	}
	if lrcTimeRe.MatchString(resp.Lrc.Lyric) {
		return resp.Lrc.Lyric, nil
	}
	if converted := yrcToLRC(resp.Yrc.Lyric); converted != "" {
		return converted, nil
	}
	return resp.Lrc.Lyric, nil
}

// ── 酷狗 ──
type kugouSong struct {
	Filename string `json:"filename"`
	SongName string `json:"songname"`
	Artist   string `json:"singername"`
	Album    string `json:"album_name"`
	Cover    string `json:"album_sizable_cover"`
	Hash320  string `json:"320hash"`
	HashFLAC string `json:"sqhash"`
	Remark   string `json:"remark"`
	Duration int    `json:"duration"`
	Hash     string `json:"hash"`
	AlbumID  any    `json:"album_id"`
	AudioID  any    `json:"audio_id"`
}

func (s kugouSong) toTrack(seq int) *Track {
	name, artist := s.SongName, s.Artist
	if first, second, ok := strings.Cut(s.Filename, " - "); ok {
		if artist == "" {
			artist = first
		}
		if name == "" {
			name = second
		}
	}
	if name == "" {
		name = s.Filename
	}
	if name == "" {
		name = s.Remark
	}
	name = stripHTML(name)
	if !validTrackID("kg", s.Hash) || name == "" {
		return nil
	}
	extra, _ := json.Marshal(map[string]any{"hash": s.Hash, "albumId": s.AlbumID, "audioId": s.AudioID, "hash320": s.Hash320, "hashFLAC": s.HashFLAC})
	return &Track{Seq: seq, Mode: "online", Name: name, Artist: stripHTML(artist), Album: stripHTML(s.Album), Duration: s.Duration,
		Platform: "kg", PlatformID: s.Hash, Cover: discoveryCover(s.Cover), Extra: extra}
}

func kugouPlaylist(ctx context.Context, id string, limit int) (*PlaylistData, error) {
	pd := &PlaylistData{Name: "酷狗歌单 " + id}
	pageSize := 300
	if limit > 0 {
		pageSize = min(limit, pageSize)
	}
	for page := 1; ; page++ {
		var resp struct {
			Status int `json:"status"`
			Data   struct {
				Total int         `json:"total"`
				Info  []kugouSong `json:"info"`
			} `json:"data"`
		}
		u := fmt.Sprintf("https://mobileservice.kugou.com/api/v5/special/song?specialid=%s&page=%d&pagesize=%d&version=9108&area_code=1&plat=0&with_res_tag=1", url.QueryEscape(id), page, pageSize)
		if err := httpJSON(ctx, u, nil, &resp); err != nil {
			return nil, err
		}
		if resp.Status != 0 && resp.Status != 1 {
			return nil, fmt.Errorf("酷狗歌单返回状态 %d", resp.Status)
		}
		pd.Total = max(pd.Total, resp.Data.Total)
		for _, song := range resp.Data.Info {
			if track := song.toTrack(len(pd.Tracks)); track != nil {
				pd.Tracks = append(pd.Tracks, track)
			}
			if limit > 0 && len(pd.Tracks) == limit {
				break
			}
		}
		if limit > 0 || len(resp.Data.Info) < pageSize || resp.Data.Total > 0 && page*pageSize >= resp.Data.Total {
			break
		}
		if page >= 20 {
			return nil, fmt.Errorf("酷狗歌单超过 6000 首曲目的导入上限")
		}
	}
	if len(pd.Tracks) == 0 {
		return nil, fmt.Errorf("酷狗歌单为空或 ID 不对（需要 specialid 数字）")
	}
	var details struct {
		Data kugouDiscoverPlaylist `json:"data"`
	}
	metaCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	u := "https://mobileservice.kugou.com/api/v5/special/info?version=9108&plat=0&area_code=1&specialid=" + url.QueryEscape(id)
	if err := httpJSON(metaCtx, u, nil, &details); err == nil {
		if name := stripHTML(details.Data.Name); name != "" {
			pd.Name = name
		}
		pd.Cover = discoveryCover(details.Data.Cover)
	}
	return pd, nil
}

func kugouSearch(ctx context.Context, keyword string, limit int) ([]*Track, error) {
	var resp struct {
		Status int `json:"status"`
		Data   struct {
			Lists []struct {
				SongName   string `json:"SongName"`
				SingerName string `json:"SingerName"`
				AlbumName  string `json:"AlbumName"`
				Duration   int    `json:"Duration"`
				FileHash   string `json:"FileHash"`
				Hash320    string `json:"HQFileHash"`
				HashFLAC   string `json:"SQFileHash"`
				AlbumID    any    `json:"AlbumID"`
				AudioID    any    `json:"Audioid"`
				Image      string `json:"Image"`
			} `json:"lists"`
		} `json:"data"`
	}
	u := fmt.Sprintf("https://songsearch.kugou.com/song_search_v2?keyword=%s&page=1&pagesize=%d&platform=WebFilter",
		url.QueryEscape(keyword), limit)
	if err := httpJSON(ctx, u, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Status != 0 && resp.Status != 1 {
		return nil, fmt.Errorf("酷狗搜索返回状态 %d", resp.Status)
	}
	var out []*Track
	for i, s := range resp.Data.Lists {
		if !validTrackID("kg", s.FileHash) || strings.TrimSpace(s.SongName) == "" {
			continue
		}
		extra, _ := json.Marshal(map[string]any{"hash": s.FileHash, "albumId": s.AlbumID, "audioId": s.AudioID, "hash320": s.Hash320, "hashFLAC": s.HashFLAC})
		out = append(out, &Track{Seq: i, Mode: "online", Name: stripHTML(s.SongName),
			Artist: stripHTML(s.SingerName), Album: stripHTML(s.AlbumName), Duration: s.Duration,
			Platform: "kg", PlatformID: s.FileHash,
			Cover: strings.Replace(s.Image, "{size}", "400", 1), Extra: extra})
	}
	return out, nil
}

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

func stripHTML(s string) string {
	return strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(s, "")))
}

var platformNames = map[string]string{"wy": "网易云", "kg": "酷狗"}
var searchPlatformOrder = []string{"wy", "kg"}
var numericID = regexp.MustCompile(`^[0-9]{1,20}$`)
var kugouHash = regexp.MustCompile(`(?i)^[a-f0-9]{32}$`)

func validTrackID(platform, id string) bool {
	return platform == "wy" && numericID.MatchString(id) || platform == "kg" && kugouHash.MatchString(id)
}

func parsePlaylistInput(input, hint string) (string, string) {
	input = strings.TrimSpace(input)
	if hint != "" && platformNames[hint] == "" {
		return "", ""
	}
	if numericID.MatchString(input) {
		if hint == "" {
			hint = "wy"
		}
		return hint, input
	}
	u, err := url.Parse(input)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return "", ""
	}
	host := strings.ToLower(u.Hostname())
	platform := ""
	var id string
	switch {
	case host == "music.163.com" || strings.HasSuffix(host, ".music.163.com"):
		platform = "wy"
		if strings.HasPrefix(u.Fragment, "/") {
			if fragment, err := url.Parse(u.Fragment); err == nil {
				u = fragment
			}
		}
		if u.Path == "/playlist" || u.Path == "/m/playlist" {
			id = u.Query().Get("id")
		} else if strings.HasPrefix(u.Path, "/playlist/") {
			id = strings.TrimSuffix(strings.TrimPrefix(u.Path, "/playlist/"), "/")
		}
	case host == "kugou.com" || strings.HasSuffix(host, ".kugou.com"):
		platform = "kg"
		id = u.Query().Get("specialid")
		path := strings.TrimPrefix(u.Path, "/yy")
		if id == "" && strings.HasPrefix(path, "/special/single/") {
			id = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(path, "/special/single/"), "/"), ".html")
		}
	}
	if platform == "" || (hint != "" && hint != platform) || !numericID.MatchString(id) {
		return "", ""
	}
	return platform, id
}

func fetchPlaylist(ctx context.Context, platform, id string) (*PlaylistData, error) {
	return fetchPlaylistLimit(ctx, platform, id, 0)
}

func fetchPlaylistLimit(ctx context.Context, platform, id string, limit int) (*PlaylistData, error) {
	if rankID, ok := strings.CutPrefix(id, "rank:"); ok && platform == "kg" && numericID.MatchString(rankID) {
		return kugouRanking(ctx, rankID, limit)
	}
	if !numericID.MatchString(id) {
		return nil, fmt.Errorf("无效的歌单 ID")
	}
	switch platform {
	case "wy":
		return neteasePlaylist(ctx, id, limit)
	case "kg":
		return kugouPlaylist(ctx, id, limit)
	default:
		return nil, fmt.Errorf("仅支持网易云和酷狗歌单")
	}
}

func searchPlatform(ctx context.Context, platform, keyword string, limit int) ([]*Track, error) {
	switch platform {
	case "wy":
		return neteaseSearch(ctx, keyword, limit)
	case "kg":
		return kugouSearch(ctx, keyword, limit)
	default:
		return nil, fmt.Errorf("仅支持网易云和酷狗搜索")
	}
}

type platformSearch struct {
	tracks []*Track
	err    error
}

func searchPlatforms(ctx context.Context, platforms []string, query string, limit int) []platformSearch {
	results := make([]platformSearch, len(platforms))
	var pending sync.WaitGroup
	for i, platform := range platforms {
		pending.Go(func() { results[i].tracks, results[i].err = searchPlatform(ctx, platform, query, limit) })
	}
	pending.Wait()
	return results
}
