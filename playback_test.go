package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const sampleHash = "0123456789ABCDEF0123456789ABCDEF"
const fixturePassword = "fixture-test-only"

// A silent PCM fixture with title and artist metadata. It has no musical content.
func silentAudio() []byte {
	var wave bytes.Buffer
	put32 := func(n uint32) { _ = binary.Write(&wave, binary.LittleEndian, n) }
	put16 := func(n uint16) { _ = binary.Write(&wave, binary.LittleEndian, n) }
	const samples = 48000 * 14
	metadata := "INFOINAM\x08\x00\x00\x00Silence\x00IART\x08\x00\x00\x00TuneDav\x00"
	wave.WriteString("RIFF")
	put32(36 + samples*2 + uint32(8+len(metadata)))
	wave.WriteString("WAVEfmt ")
	put32(16)
	put16(1)
	put16(1)
	put32(48000)
	put32(96000)
	put16(2)
	put16(16)
	wave.WriteString("LIST")
	put32(uint32(len(metadata)))
	wave.WriteString(metadata)
	wave.WriteString("data")
	put32(samples * 2)
	wave.Write(make([]byte, samples*2))
	return wave.Bytes()
}

func silentMP3() []byte {
	var tags, file bytes.Buffer
	for _, tag := range []struct{ id, text string }{{"TIT2", "Silence"}, {"TPE1", "TuneDav"}, {"TALB", "Protocol Test"}} {
		tags.WriteString(tag.id)
		_ = binary.Write(&tags, binary.BigEndian, uint32(len(tag.text)+1))
		tags.Write([]byte{0, 0, 0})
		tags.WriteString(tag.text)
	}
	file.Write([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, byte(tags.Len())})
	file.Write(tags.Bytes())
	frame := make([]byte, 417)
	copy(frame, []byte{0xff, 0xfb, 0x90, 0x00})
	for range 536 {
		file.Write(frame)
	}
	return file.Bytes()
}

func fixtureSource(returnValue string) string {
	return `lx.on('request', ({source,action,info})=>{
if(action!=='musicUrl'||!info.musicInfo.songmid) throw Error('invalid test request');
return ` + returnValue + `;
});lx.send('inited',{sources:{wy:{qualitys:['128k']},kg:{qualitys:['128k']},tx:{qualitys:['128k']}}});`
}

func fixtureApp(t *testing.T, upstream string, client *http.Client) *App {
	t.Helper()
	a, err := openApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.db.Close() })
	if err := a.createUser("admin", fixturePassword, "admin"); err != nil {
		t.Fatal(err)
	}
	a.mediaHTTP = client
	a.setSetting("resolve_mode", "serial")
	a.setSetting("preload", "0")
	a.setSetting("sort_mode", "manual")
	for _, item := range []struct{ name, expression string }{
		{"HTML fixture", strconv.Quote(upstream + "/invalid")},
		{"Silent fixture", `Promise.resolve({url:` + strconv.Quote(upstream+"/audio") + `})`},
	} {
		s, err := a.importSource(item.name, fixtureSource(item.expression), "", false)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(s.Platforms, ",") != "wy,kg" {
			t.Fatalf("platforms: %v", s.Platforms)
		}
	}
	for _, platform := range searchPlatformOrder {
		id := "10001"
		if platform == "kg" {
			id = sampleHash
		}
		tracks := []*Track{{Mode: "online", Platform: platform, PlatformID: id, Name: "Silence", Artist: "TuneDav", Album: "Protocol test", Duration: 14}}
		if _, err := a.storePlaylist(context.Background(), 0, platform, "100", &PlaylistData{Name: platformNames[platform] + " 测试", Tracks: tracks}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.Exec(`INSERT INTO lyrics(track_key,lrc,source,updated_at) VALUES(?,?,'fixture',?)`, platform+":"+id, "[00:00.0]Start\n[00:05.00]Five seconds", time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func fixtureUpstream(audio []byte, probes, invalid *atomic.Int32) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/invalid", func(w http.ResponseWriter, r *http.Request) {
		invalid.Add(1)
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html>upstream error</html>")
	})
	mux.HandleFunc("/audio", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-63" {
			probes.Add(1)
		}
		name, kind := "silence.mp3", "audio/mpeg"
		if bytes.HasPrefix(audio, []byte("RIFF")) {
			name, kind = "silence.wav", "audio/wav"
		}
		w.Header().Set("Content-Type", kind)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(audio))
	})
	return mux
}

func fixtureRequest(t *testing.T, client *http.Client, method, endpoint, body string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	r, err := http.NewRequest(method, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	b, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, b
}

func TestWebDAVAndBrowserSharePlayableLink(t *testing.T) {
	audio := silentAudio()
	var probes, invalid atomic.Int32
	upstream := httptest.NewServer(fixtureUpstream(audio, &probes, &invalid))
	defer upstream.Close()
	a := fixtureApp(t, upstream.URL, upstream.Client())
	server := httptest.NewServer(a.routes())
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Jar, _ = cookiejar.New(nil)
	basic := "Basic YWRtaW46Zml4dHVyZS10ZXN0LW9ubHk="
	if r, _ := fixtureRequest(t, client, "PROPFIND", server.URL+"/dav/", "", nil); r.StatusCode != 401 {
		t.Fatalf("unauthenticated WebDAV: %d", r.StatusCode)
	}
	if r, _ := fixtureRequest(t, client, "POST", server.URL+"/api/login", `{"username":"admin","password":"`+fixturePassword+`"}`, nil); r.StatusCode != 200 {
		t.Fatalf("browser login: %d", r.StatusCode)
	}
	for i, platform := range searchPlatformOrder {
		t.Run(platform, func(t *testing.T) {
			playlistID := int64(i + 1)
			track := a.playlistTracks(playlistID)[0]
			folder := fmt.Sprintf("/dav/1/%d/", playlistID)
			before := probes.Load()
			props := `<d:propfind xmlns:d="DAV:" xmlns:t="urn:test"><d:prop><d:displayname/><d:getcontentlength/><d:getcontentduration/><t:unknown/></d:prop></d:propfind>`
			r, listing := fixtureRequest(t, client, "PROPFIND", server.URL+folder, props, map[string]string{"Authorization": basic, "Depth": "1"})
			if r.StatusCode != 207 || !strings.Contains(string(listing), "Silence") || !strings.Contains(string(listing), "404 Not Found") || probes.Load() != before {
				t.Fatalf("unexpected listing: %d %s", r.StatusCode, listing)
			}
			if !bytes.Contains(listing, []byte("<D:displayname>Silence.mp3</D:displayname>")) ||
				!bytes.Contains(listing, []byte("<D:getcontentduration>14</D:getcontentduration>")) {
				t.Fatalf("unexpected audio metadata in PROPFIND: %s", listing)
			}
			href := folder + "Silence.mp3"
			r, b := fixtureRequest(t, client, "HEAD", server.URL+href, "", map[string]string{"Authorization": basic})
			if r.StatusCode != 200 || r.ContentLength != int64(len(audio)) || r.Header.Get("Content-Type") != "audio/wav" || r.Header.Get("Content-Duration") != "14" || len(b) != 0 {
				t.Fatalf("HEAD: HTTP %d, size %d, headers %v", r.StatusCode, r.ContentLength, r.Header)
			}
			r, b = fixtureRequest(t, client, "GET", server.URL+href, "", map[string]string{"Authorization": basic, "Range": "bytes=128-255"})
			if r.StatusCode != 206 || r.Header.Get("Location") != "" || r.Header.Get("Content-Range") != fmt.Sprintf("bytes 128-255/%d", len(audio)) || !bytes.Equal(b, audio[128:256]) {
				t.Fatalf("GET range: HTTP %d, headers %v, body size %d", r.StatusCode, r.Header, len(b))
			}
			r, b = fixtureRequest(t, client, "POST", server.URL+"/api/play", fmt.Sprintf(`{"track_id":%d}`, track.ID), nil)
			var play resolveResult
			if r.StatusCode != 200 || json.Unmarshal(b, &play) != nil || !play.Cached || play.Quality != "128k" || play.Source != "Silent fixture" || !strings.HasPrefix(play.URL, "/api/media/") {
				t.Fatalf("browser playback: %d %s", r.StatusCode, b)
			}
			r, b = fixtureRequest(t, client, "GET", server.URL+play.URL, "", map[string]string{"Range": "bytes=0-11"})
			if r.StatusCode != 206 || !bytes.Equal(b, audio[:12]) || probes.Load() != before+1 {
				t.Fatalf("browser media: %d, %q, probes %d", r.StatusCode, b, probes.Load()-before)
			}
		})
	}
	if got := invalid.Load(); got != 2 {
		t.Fatalf("HTML-source attempts: %d", got)
	}
}

func TestParallelResolutionCoalesces(t *testing.T) {
	var probes, invalid atomic.Int32
	upstream := httptest.NewServer(fixtureUpstream(silentMP3(), &probes, &invalid))
	defer upstream.Close()
	a := fixtureApp(t, upstream.URL, upstream.Client())
	track := a.playlistTracks(1)[0]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var workers sync.WaitGroup
	for range 16 {
		workers.Go(func() {
			if result, err := a.resolveTrack(ctx, track, "320k", 0); err != nil || result.Quality != "128k" {
				t.Errorf("concurrent playback: %+v %v", result, err)
			}
		})
	}
	workers.Wait()
	if probes.Load() != 1 || invalid.Load() != 1 {
		t.Fatalf("coalescing: probes=%d, invalid=%d", probes.Load(), invalid.Load())
	}
}

func TestLinkExpiryAndRefreshFallback(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	deadline := now.Add(time.Minute)
	if got := linkExpiry("https://example.com/audio?expires="+strconv.FormatInt(deadline.Unix(), 10), now); !got.Equal(deadline.Add(-15 * time.Second)) {
		t.Fatalf("expiry: %v", got)
	}
	audio := silentAudio()
	var broken atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/one" && broken.Load() {
			http.Error(w, "expired", 403)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		http.ServeContent(w, r, "silence.wav", time.Time{}, bytes.NewReader(audio))
	}))
	defer upstream.Close()
	a := fixtureApp(t, upstream.URL, upstream.Client())
	if _, err := a.db.Exec(`DELETE FROM sources`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/one", "/two"} {
		if _, err := a.importSource(path, fixtureSource(strconv.Quote(upstream.URL+path)), "", false); err != nil {
			t.Fatal(err)
		}
	}
	track := a.playlistTracks(1)[0]
	if _, err := a.resolveTrack(context.Background(), track, "128k", 0); err != nil {
		t.Fatal(err)
	}
	broken.Store(true)
	r := httptest.NewRequest(http.MethodGet, "/dav/fixture", nil)
	r.Header.Set("Range", "bytes=4-9")
	w := httptest.NewRecorder()
	a.serveOnline(w, r, track, "128k", false, false)
	if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), audio[4:10]) {
		t.Fatalf("expired link fallback: %d %s", w.Code, w.Body.String())
	}
	if next, ok := a.cachedLink(track, "128k"); !ok || next.Source != "/two" {
		t.Fatalf("replacement source not cached: %+v", next)
	}
}

func TestSourceDeadlineAllowsNextInvocation(t *testing.T) {
	script := `lx.on('request', ({info})=>{if(info.stall)while(true){};return 'ok'});lx.send('inited',{sources:{wy:{}}});`
	runtime := newSourceRuntime(1, "deadline fixture", script)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := runtime.invoke(ctx, "musicUrl", map[string]any{"source": "wy", "stall": true}); err == nil {
		t.Fatal("expected deadline to interrupt script")
	}
	if value, err := runtime.invoke(context.Background(), "musicUrl", map[string]any{"source": "wy"}); err != nil || value != "ok" {
		t.Fatalf("script after timeout: %v %v", value, err)
	}
}

func TestRefreshPreservesTrackIDAndFavorite(t *testing.T) {
	a := fixtureApp(t, "http://example.com", http.DefaultClient)
	before := a.playlistTracks(1)[0]
	if _, err := a.db.Exec(`UPDATE tracks SET fav=1 WHERE id=?`, before.ID); err != nil {
		t.Fatal(err)
	}
	data := &PlaylistData{Name: "Refreshed", Tracks: []*Track{{Platform: "wy", PlatformID: "10002", Name: "First"}, {Platform: "wy", PlatformID: before.PlatformID, Name: "Second"}}}
	if _, err := a.storePlaylist(context.Background(), 1, "wy", "100", data); err != nil {
		t.Fatal(err)
	}
	after := a.playlistTracks(1)
	if len(after) != 2 || after[1].ID != before.ID || !after[1].Fav || after[1].Seq != 1 {
		t.Fatalf("playlist refresh lost track identity or favorite: %+v", after)
	}
	data.Tracks[1].PlatformID = "invalid"
	if _, err := a.storePlaylist(context.Background(), 1, "wy", "100", data); err == nil || len(a.playlistTracks(1)) != 2 {
		t.Fatal("invalid update must leave existing tracks intact")
	}
}

// Opt-in fixture server for a browser or WebDAV client on the local network.
func TestFixtureServer(t *testing.T) {
	bind := os.Getenv("TUNEDAV_TEST_BIND")
	if bind == "" {
		t.Skip("set TUNEDAV_TEST_BIND to expose the silent fixture")
	}
	var probes, invalid atomic.Int32
	upstream := httptest.NewServer(fixtureUpstream(silentMP3(), &probes, &invalid))
	defer upstream.Close()
	a := fixtureApp(t, upstream.URL, upstream.Client())
	listener, err := net.Listen("tcp", bind)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fmt.Printf("Fixture available at %s\n", listener.Addr())
	if err := http.Serve(listener, a.routes()); err != nil {
		t.Fatal(err)
	}
}
