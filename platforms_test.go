package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type metadataTransport func(*http.Request) (*http.Response, error)

func (f metadataTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPlaylistInputPlatformBoundary(t *testing.T) {
	for _, item := range []struct{ input, hint, platform, id string }{
		{" 25 ", "", "wy", "25"},
		{"25", "kg", "kg", "25"},
		{"https://music.163.com/#/playlist?id=27", "", "wy", "27"},
		{"https://music.163.com/playlist/29", "wy", "wy", "29"},
		{"https://www.kugou.com/yy/special/single/31.html", "", "kg", "31"},
		{"https://m.kugou.com/playlist?specialid=33", "kg", "kg", "33"},
		{"https://music.163.com/song?id=40", "", "", ""},
		{"https://music.163.com.example.com/playlist?id=40", "wy", "", ""},
		{"https://music.163.com/playlist?id=40", "kg", "", ""},
		{"123", "tx", "", ""},
	} {
		platform, id := parsePlaylistInput(item.input, item.hint)
		if platform != item.platform || id != item.id {
			t.Errorf("%q (%q): got platform=%q id=%q", item.input, item.hint, platform, id)
		}
	}
}

func TestMetadataAdapters(t *testing.T) {
	old := platformHTTP
	defer func() { platformHTTP = old }()
	platformHTTP = &http.Client{Transport: metadataTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/api/v6/playlist/detail":
			body = `{"code":200,"playlist":{"name":"NetEase fixture","trackIds":[{"id":5},{"id":9},{"id":7}],"tracks":[{"id":9,"name":"second"}]}}`
		case "/api/song/detail":
			if r.URL.Query().Get("ids") != "[5,7]" {
				t.Errorf("detail batch: %v", r.URL.Query())
			}
			body = `{"code":200,"songs":[{"id":7,"name":"third","duration":98360,"artists":[{"name":"First Artist"},{"name":"Second Artist"}],"album":{"id":70,"name":"Legacy Album","picUrl":"https://example.com/cover.jpg"}},{"id":5,"name":"first"}]}`
		case "/api/cloudsearch/pc":
			body = `{"code":200,"result":{"songs":[{"id":5,"name":"first","dt":5000,"ar":[{"name":"Artist"}],"al":{"name":"Album"}}]}}`
		case "/api/v5/special/song":
			body = `<!--KG_TAG_RES_START-->{"status":1,"data":{"total":1,"info":[{"filename":"Artist - Test & Song","duration":20,"hash":"` + sampleHash + `","album_id":100,"audio_id":80,"320hash":"1123456789ABCDEF0123456789ABCDEF"}]}}<!--KG_TAG_RES_END-->`
		case "/api/v5/special/info":
			body = `{"data":{"specialname":"Fixture Collection","imgurl":"https://example.com/{size}/cover.jpg"}}`
		case "/song_search_v2":
			body = `{"status":1,"data":{"lists":[{"SongName":"<em>Test</em> &amp; Song","SingerName":"Artist","AlbumName":"Album","FileHash":"` + sampleHash + `"}]}}`
		default:
			t.Errorf("unexpected metadata path %q", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	ctx := context.Background()
	wy, err := fetchPlaylist(ctx, "wy", "25")
	if err != nil || len(wy.Tracks) != 3 || wy.Tracks[0].Name != "first" || wy.Tracks[1].Name != "second" || wy.Tracks[2].Name != "third" {
		t.Fatalf("NetEase batch order: %+v %v", wy, err)
	}
	legacy := wy.Tracks[2]
	if legacy.Artist != "First Artist / Second Artist" || legacy.Album != "Legacy Album" || legacy.Duration != 98 || legacy.Cover != "https://example.com/cover.jpg" || legacy.extraMap()["albumId"] != float64(70) {
		t.Fatalf("NetEase legacy track detail metadata: %+v", legacy)
	}
	kg, err := fetchPlaylist(ctx, "kg", "25")
	if err != nil || len(kg.Tracks) != 1 || kg.Tracks[0].Artist != "Artist" || kg.Tracks[0].Name != "Test & Song" {
		t.Fatalf("KuGou playlist: %+v %v", kg, err)
	}
	quality := buildMusicInfo(kg.Tracks[0])["_types"].(map[string]any)["320k"].(map[string]any)
	if quality["hash"] != "1123456789ABCDEF0123456789ABCDEF" {
		t.Fatalf("KuGou quality hash: %v", quality)
	}
	results := searchPlatforms(ctx, searchPlatformOrder, "test", 5)
	for i, result := range results {
		if result.err != nil || len(result.tracks) != 1 || result.tracks[0].Platform != searchPlatformOrder[i] {
			t.Fatalf("search platform %d: %+v", i, result)
		}
	}
	if results[1].tracks[0].Name != "Test & Song" {
		t.Fatal("KuGou markup was not cleaned")
	}
	modern := results[0].tracks[0]
	if modern.Artist != "Artist" || modern.Album != "Album" || modern.Duration != 5 {
		t.Fatalf("NetEase modern search metadata: %+v", modern)
	}
}

func TestTrackMatchingRejectsAnotherRecording(t *testing.T) {
	original := &Track{Name: "Demo Song", Artist: "First / Second", Duration: 140}
	if matchScore(original, &Track{Name: "Ｄｅｍｏ　Ｓｏｎｇ", Artist: "Second", Duration: 142}) == 0 {
		t.Fatal("equivalent title and credited artist should match")
	}
	for _, candidate := range []*Track{
		{Name: "Demo Song (Live)", Artist: "First", Duration: 140},
		{Name: "Demo Song", Artist: "First Cover", Duration: 140},
		{Name: "Demo Song", Artist: "First", Duration: 177},
	} {
		if matchScore(original, candidate) != 0 {
			t.Errorf("incorrectly matched %+v", candidate)
		}
	}
}
