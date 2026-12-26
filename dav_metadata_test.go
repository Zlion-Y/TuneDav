package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dhowden/tag"
)

func TestDAVTitlePathsAndMP3Metadata(t *testing.T) {
	audio := silentMP3()
	var probes, invalid atomic.Int32
	upstream := httptest.NewServer(fixtureUpstream(audio, &probes, &invalid))
	defer upstream.Close()
	a := fixtureApp(t, upstream.URL, upstream.Client())
	track := a.playlistTracks(1)[0]
	track.Name, track.Artist, track.Album = "验收样本", "测试歌手", "测试专辑"
	if _, err := a.storePlaylist(t.Context(), 1, "wy", "100", &PlaylistData{Name: "Fixture", Tracks: []*Track{track}}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.routes())
	defer server.Close()
	client := server.Client()
	folder := server.URL + "/dav/1/1/"
	headers := map[string]string{"Authorization": "Basic YWRtaW46Zml4dHVyZS10ZXN0LW9ubHk="}
	var artwork bytes.Buffer
	if err := png.Encode(&artwork, image.NewRGBA(image.Rect(0, 0, 28, 28))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.coverDir, "wy_10001.jpg"), artwork.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	r, body := fixtureRequest(t, client, "PROPFIND", folder, "", map[string]string{"Authorization": headers["Authorization"], "Depth": "1"})
	audioName := url.PathEscape("验收样本.mp3")
	lyricName := url.PathEscape("验收样本.lrc")
	if r.StatusCode != 207 || !bytes.Contains(body, []byte("/dav/1/1/"+audioName+"?tags=3</D:href>")) ||
		!bytes.Contains(body, []byte("/dav/1/1/"+lyricName+"</D:href>")) || bytes.Contains(body, []byte("测试歌手.mp3")) {
		t.Fatalf("WebDAV listing: %d %s", r.StatusCode, body)
	}
	beforeSize, _, ok := a.davResolve("/dav/1/1/验收样本.mp3", false)
	if !ok || beforeSize.size != -1 || strings.Contains(beforeSize.propXML(nil, false), "getcontentlength") {
		t.Fatal("unresolved online tracks must not report a guessed size")
	}
	tagBytes := buildDAVMP3Tag(track, davCoverThumbnail(artwork.Bytes()), "[00:00.0]Start\n[00:05.00]Five seconds")
	full := append(bytes.Clone(tagBytes), audio...)
	r, _ = fixtureRequest(t, client, "HEAD", folder+audioName, "", headers)
	if r.StatusCode != 200 || r.ContentLength != int64(len(full)) {
		t.Fatalf("WebDAV HEAD representation size: %d %d", r.StatusCode, r.ContentLength)
	}
	r, body = fixtureRequest(t, client, "GET", folder+audioName, "", headers)
	if r.StatusCode != 200 || !bytes.Equal(body, full) {
		t.Fatalf("WebDAV full representation: %d %d bytes", r.StatusCode, len(body))
	}
	metadata, err := tag.ReadFrom(bytes.NewReader(body))
	if err != nil || metadata.Title() != track.Name || metadata.Artist() != track.Artist || metadata.Album() != track.Album {
		t.Fatalf("MP3 metadata: %+v %v", metadata, err)
	}
	if pic := metadata.Picture(); pic == nil || pic.MIMEType != "image/jpeg" || len(pic.Data) == 0 || !bytes.Contains(body[:davMetadataBudget], []byte("USLT")) {
		t.Fatal("cover or embedded lyric missing")
	}
	for _, span := range [][2]int{{0, 10}, {len(tagBytes) - 5, len(tagBytes) + 8}, {len(full) - 29, len(full) - 1}} {
		first, last := span[0], span[1]
		headers["Range"] = fmt.Sprintf("bytes=%d-%d", first, last)
		r, body = fixtureRequest(t, client, "GET", folder+audioName, "", headers)
		if r.StatusCode != 206 || r.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", first, last, len(full)) ||
			!bytes.Equal(full[first:last+1], body) {
			t.Fatalf("WebDAV range %d-%d: %d %v, %d bytes", first, last, r.StatusCode, r.Header, len(body))
		}
	}
	headers["Range"] = fmt.Sprintf("bytes=%d-", len(full))
	r, _ = fixtureRequest(t, client, "GET", folder+audioName, "", headers)
	if r.StatusCode != 416 || r.Header.Get("Content-Range") != fmt.Sprintf("bytes */%d", len(full)) {
		t.Fatalf("WebDAV unsatisfiable range: %d %v", r.StatusCode, r.Header)
	}
	delete(headers, "Range")
	r, lyric := fixtureRequest(t, client, "GET", folder+lyricName, "", headers)
	if r.StatusCode != 200 || !strings.Contains(string(lyric), "Five seconds") {
		t.Fatalf("WebDAV sidecar path: %d %q", r.StatusCode, lyric)
	}
	r, _ = fixtureRequest(t, client, "HEAD", folder+fmt.Sprintf("%d-001-Silence.mp3", track.ID), "", headers)
	if r.StatusCode != 200 || r.ContentLength != int64(len(full)) {
		t.Fatalf("legacy URL no longer works: %d", r.StatusCode)
	}
	track.Name = "更新后的标题"
	if _, err := a.storePlaylist(context.Background(), 1, "wy", "100", &PlaylistData{Name: "Fixture", Tracks: []*Track{track}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := fixtureRequest(t, client, "HEAD", folder+url.PathEscape(track.Name+".mp3"), "", headers); r.StatusCode != 200 {
		t.Fatalf("updated title lookup: %d", r.StatusCode)
	}
}

func TestYRCFallbackProducesTimedLRC(t *testing.T) {
	got := yrcToLRC("[1234,500](1234,250,0)示(1484,250,0)例\n[61500,500](61500,500,0)下一行")
	if got != "[00:01.234]示例\n[01:01.500]下一行\n" {
		t.Fatalf("wrong LRC: %q", got)
	}
}

func TestDAVCoverRetainsLargeArtworkAndDoesNotUpscale(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1024, 768))
	for y := range 768 {
		for x := range 1024 {
			img.SetRGBA(x, y, color.RGBA{R: byte(x / 4), G: byte(y / 3), B: byte((x + y) / 7), A: 255})
		}
	}
	var large bytes.Buffer
	if err := png.Encode(&large, img); err != nil {
		t.Fatal(err)
	}
	cover := davCoverThumbnail(large.Bytes())
	config, err := jpeg.DecodeConfig(bytes.NewReader(cover))
	if err != nil || config.Width != 768 || config.Height != 576 || len(cover) > davCoverMaxBytes {
		t.Fatalf("cover: %dx%d, %d bytes, %v", config.Width, config.Height, len(cover), err)
	}
	var small bytes.Buffer
	if err := jpeg.Encode(&small, img.SubImage(image.Rect(0, 0, 160, 120)), nil); err != nil {
		t.Fatal(err)
	}
	if result := davCoverThumbnail(small.Bytes()); !bytes.Equal(result, small.Bytes()) {
		t.Fatal("small JPEG should be returned byte-for-byte")
	}
}

func TestDAVFLACLayoutKeepsOriginalAudioAndMetadata(t *testing.T) {
	streamInfo := make([]byte, 34)
	copy(streamInfo, []byte{0x10, 0, 0x10, 0})
	const sampleRateAndChannels uint64 = (44100 << 44) | (15 << 36) | 44100
	binary.BigEndian.PutUint64(streamInfo[10:18], sampleRateAndChannels)
	original := append([]byte("fLaC\x00\x00\x00\x22"), streamInfo...)
	comments := davFLACComments(&Track{Name: "Original"}, "", []string{"GENRE=Fixture"})
	original = append(original, 0x84, 0, 0, byte(len(comments)))
	original = append(original, comments...)
	audio := []byte{0xff, 0xf8, 0x11, 0x22, 0x33, 0x44}
	file := append(bytes.Clone(original), audio...)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/flac")
		http.ServeContent(w, r, "fixture.flac", time.Time{}, bytes.NewReader(file))
	}))
	defer upstream.Close()
	a := fixtureApp(t, upstream.URL, upstream.Client())
	track := a.playlistTracks(1)[0]
	result := &resolveResult{URL: upstream.URL, Media: mediaInfo{Size: int64(len(file)), ContentType: "audio/flac"}, davFLAC: &davFLACState{}}
	layout, ok := a.davMediaLayout(t.Context(), result, track)
	if !ok || layout.skip != int64(len(original)) || layout.info.Size != int64(len(file))+davMetadataBudget {
		t.Fatalf("incorrect FLAC layout: %+v", layout)
	}
	request := httptest.NewRequest(http.MethodGet, "/dav/fixture.flac", nil)
	w := httptest.NewRecorder()
	if err := a.streamDAVMedia(w, request, result, layout); err != nil {
		t.Fatal(err)
	}
	have := w.Body.Bytes()
	if w.Code != 200 || int64(len(have)) != layout.info.Size || !bytes.Equal(have[layout.prefixSize:], audio) {
		t.Fatal("FLAC audio bytes or size changed")
	}
	meta, err := tag.ReadFrom(bytes.NewReader(have))
	if err != nil || meta.Title() != track.Name || meta.Artist() != track.Artist || meta.Album() != track.Album || meta.Genre() != "Fixture" {
		t.Fatalf("FLAC metadata: %+v %v", meta, err)
	}
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-", layout.prefixSize-2))
	w = httptest.NewRecorder()
	if err := a.streamDAVMedia(w, request, result, layout); err != nil || w.Code != 206 || !bytes.Equal(w.Body.Bytes(), have[layout.prefixSize-2:]) {
		t.Fatalf("FLAC range: %d %v", w.Code, err)
	}
}

func TestDAVTitleCollisionsKeepSidecarNamesDistinct(t *testing.T) {
	tracks := []*Track{
		{ID: 4, Mode: "local", Name: "Cover"},
		{ID: 3, Mode: "local", Name: "Same (2)"},
		{ID: 2, Mode: "local", Name: "Same"},
		{ID: 1, Mode: "local", Name: "Same"},
	}
	index := buildDAVNameIndex(tracks)
	for id, want := range map[int64]string{1: "Same", 2: "Same (3)", 3: "Same (2)", 4: "Cover (2)"} {
		if index.byID[id] != want || index.byStem[strings.ToLower(want)] != id {
			t.Fatalf("duplicate title %d: %+v", id, index)
		}
	}
}
