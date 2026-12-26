package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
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
			hash := firstHash
			if r.URL.Query().Get("page") == "2" {
				hash = secondHash
			}
			body = fmt.Sprintf(`{"info":{"rankname":"KG hits"},"songs":{"total":2,"pagesize":1,"list":[{"hash":"%s","filename":"Singer - Track","duration":14}]}}`, hash)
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
	preview, err := fetchPlaylistLimit(context.Background(), "kg", "rank:8888", 1)
	if err != nil || len(preview.Tracks) != 1 || preview.Total != 2 || preview.Tracks[0].Artist != "Singer" {
		t.Fatalf("rank preview: %+v %v", preview, err)
	}
	full, err := fetchPlaylist(context.Background(), "kg", "rank:8888")
	if err != nil || len(full.Tracks) != 2 || full.Tracks[1].PlatformID != secondHash {
		t.Fatalf("rank full import: %+v %v", full, err)
	}
}
