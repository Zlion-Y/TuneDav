package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDiscoveryFeedsCacheAndKuGouRankPaging(t *testing.T) {
	old := platformHTTP
	defer func() { platformHTTP = old }()
	var fetches atomic.Int32
	const firstHash = "0123456789ABCDEF0123456789ABCDEF"
	const secondHash = "1123456789ABCDEF0123456789ABCDEF"
	platformHTTP = &http.Client{Transport: metadataTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		p := r.URL.Path
		switch p {
		case "/api/toplist":
			body = `{"code":200,"list":[{"id":123,"name":"WY hits","coverImgUrl":"http://example.com/cover.jpg","trackCount":100}]}`
		case "/api/personalized/playlist":
			body = `{"code":200,"result":[{"id":124,"name":"WY recommendations","picUrl":"https://example.com/art.jpg"}]}`
		case "/rank/list":
			body = `{"rank":{"list":[{"rankid":8888,"rankname":"KG hits","imgurl":"http://example.com/{size}/cover.jpg"}]}}`
		case "/plist/index":
			body = `{"plist":{"list":{"info":[{"specialid":127,"specialname":"KG recommendations","songcount":40}]}}}`
		case "/rank/info/8888":
			body = fmt.Sprintf(`{"info":{"rankname":"KG hits"},"songs":{"total":2,"list":[{"hash":"%s","filename":"Singer - Track","duration":14}]}}`, firstHash)
		case "/api/v3/rank/song":
			body = fmt.Sprintf(`{"status":1,"data":{"total":2,"info":[{"hash":"%s","filename":"Singer - Track","duration":14},{"hash":"%s","filename":"Singer - Track 2","duration":14}]}}`, firstHash, secondHash)
		default:
			return nil, fmt.Errorf("unexpected endpoint: %s", p)
		}
		fetches.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	var cache discoveryCache
	page := cache.get(t.Context())
	if len(page.Charts) != 2 || len(page.Recommendations) != 2 || len(page.Unavailable) != 0 || page.Charts[1].Cover != "https://example.com/480/cover.jpg" {
		t.Fatalf("discovery page: %+v", page)
	}
	_ = cache.get(t.Context())
	if got := fetches.Load(); got != 4 {
		t.Fatalf("discovery was not cached: %d fetches", got)
	}
	if discoveryPlaylistID("kg", "rank", "8888") != "rank:8888" || discoveryPlaylistID("tx", "rank", "8888") != "" {
		t.Fatal("bad discovery platform routing")
	}
	full, err := fetchPlaylist(context.Background(), "kg", "rank:8888")
	if err != nil || len(full.Tracks) != 2 || full.Total != 2 || full.Tracks[0].Artist != "Singer" || full.Tracks[1].PlatformID != secondHash {
		t.Fatalf("rank full import: %+v %v", full, err)
	}
}

func TestDiscoveryPlaylistReturnsAllRankPages(t *testing.T) {
	old := platformHTTP
	t.Cleanup(func() { platformHTTP = old })
	platformHTTP = &http.Client{Transport: metadataTransport(func(r *http.Request) (*http.Response, error) {
		mobile := r.URL.Path == "/rank/info/8888"
		start, end := 1, 100
		if mobile {
			end = 30
		} else if r.URL.Path != "/api/v3/rank/song" || r.URL.Query().Get("pagesize") != "100" {
			return nil, fmt.Errorf("unexpected request: %s", r.URL)
		} else if r.URL.Query().Get("page") == "2" {
			start, end = 101, 145
		}
		var songs []string
		for i := start; i <= end; i++ {
			songs = append(songs, fmt.Sprintf(`{"hash":"%032x","filename":"Singer - Track %d","duration":14}`, i, i))
		}
		body := `{"status":1,"data":{"total":145,"info":[` + strings.Join(songs, ",") + `]}}`
		if mobile {
			body = `{"info":{"rankname":"Fixture"},"songs":{"total":145,"list":[` + strings.Join(songs, ",") + `]}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	a := fixtureApp(t, "https://example.com", http.DefaultClient)
	server := httptest.NewServer(a.routes())
	defer server.Close()
	token := a.newSession(a.checkPassword("admin", fixturePassword))
	r, body := fixtureRequest(t, server.Client(), "GET", server.URL+"/api/discover/kg/rank/8888", "", map[string]string{"Authorization": "Bearer " + token})
	var preview struct {
		Count  int
		Tracks []*Track
	}
	if r.StatusCode != 200 || json.Unmarshal(body, &preview) != nil || preview.Count != 145 || len(preview.Tracks) != 145 || preview.Tracks[144].Name != "Track 145" {
		t.Fatalf("preview code %d, total %d, returned %d", r.StatusCode, preview.Count, len(preview.Tracks))
	}
}
