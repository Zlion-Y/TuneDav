package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func mediaURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		(u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("音源未提供有效的 HTTP 音频地址")
	}
	u.Fragment = ""
	return u, nil
}

func publicIP(ip net.IP) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate() &&
		!(ip.To4() != nil && ip.To4()[0] == 100 && ip.To4()[1]&0xc0 == 64)
}

func publicTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DisableCompression = true
	t.ResponseHeaderTimeout = 8 * time.Second
	t.MaxIdleConnsPerHost = 8
	dialer := &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if !publicIP(ip.IP) {
				return nil, errors.New("音源目标地址不在公网")
			}
		}
		for _, ip := range ips {
			var conn net.Conn
			conn, err = dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
		}
		return nil, fmt.Errorf("音源目标连接失败: %w", err)
	}
	return t
}

var publicMediaClient = &http.Client{Transport: publicTransport(), CheckRedirect: func(r *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("音源跳转过多")
	}
	_, err := mediaURL(r.URL.String())
	return err
}}

type mediaInfo struct {
	ContentType string
	Size        int64
	Ranges      bool
	ETag        string
	Modified    string
}

func (a *App) openMedia(ctx context.Context, rawURL, byteRange string) (*http.Response, error) {
	u, err := mediaURL(rawURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept-Encoding", "identity")
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	return a.mediaHTTP.Do(req)
}

func audioType(header string) string {
	ct, _, _ := mime.ParseMediaType(header)
	if strings.HasPrefix(ct, "audio/") || ct == "application/ogg" {
		return ct
	}
	return ""
}

func sniffAudio(body *bufio.Reader) string {
	b, _ := body.Peek(12)
	if len(b) < 4 {
		return ""
	}
	switch {
	case b[0] == 0xff && b[1]&0xf6 == 0xf0:
		return "audio/aac"
	case string(b[:3]) == "ID3" || b[0] == 0xff && b[1]&0xe0 == 0xe0:
		return "audio/mpeg"
	case string(b[:4]) == "fLaC":
		return "audio/flac"
	case string(b[:4]) == "OggS":
		return "audio/ogg"
	case len(b) >= 8 && string(b[4:8]) == "ftyp":
		return "audio/mp4"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE":
		return "audio/wav"
	default:
		return ""
	}
}

func responseMediaInfo(resp *http.Response, body *bufio.Reader, known mediaInfo) (mediaInfo, error) {
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return mediaInfo{}, fmt.Errorf("音频上游 HTTP %d", resp.StatusCode)
	}
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return mediaInfo{}, errors.New("音频上游未返回原始字节")
	}
	ct := audioType(resp.Header.Get("Content-Type"))
	if ct == "" {
		raw, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if raw == "" || raw == "application/octet-stream" {
			if resp.StatusCode == http.StatusOK || strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes 0-") {
				ct = sniffAudio(body)
			} else {
				ct = known.ContentType
			}
		}
	}
	if ct == "" || resp.ContentLength == 0 {
		return mediaInfo{}, errors.New("音频上游返回的内容无法播放")
	}
	info := mediaInfo{ContentType: ct, Size: resp.ContentLength, ETag: resp.Header.Get("ETag"), Modified: resp.Header.Get("Last-Modified")}
	if resp.StatusCode == http.StatusPartialContent {
		var first, last, total int64
		if _, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &first, &last, &total); err != nil ||
			first < 0 || last < first || last >= total || (resp.ContentLength >= 0 && resp.ContentLength != last-first+1) {
			return mediaInfo{}, errors.New("音频上游 Range 响应无效")
		}
		info.Size, info.Ranges = total, true
	} else {
		info.Ranges = strings.EqualFold(resp.Header.Get("Accept-Ranges"), "bytes")
	}
	return info, nil
}

func (a *App) probeMedia(ctx context.Context, rawURL string) (mediaInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	resp, err := a.openMedia(ctx, rawURL, "bytes=0-63")
	if err != nil {
		return mediaInfo{}, errors.New("无法连接音频上游")
	}
	defer resp.Body.Close()
	return responseMediaInfo(resp, bufio.NewReader(resp.Body), mediaInfo{})
}

func mediaHead(w http.ResponseWriter, info mediaInfo) {
	mediaHeaders(w.Header(), info)
	if info.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
}

func setDurationHeader(header http.Header, duration int) {
	if duration > 0 {
		header.Set("Content-Duration", strconv.Itoa(duration))
	}
}

func mediaHeaders(header http.Header, info mediaInfo) {
	header.Set("Content-Type", info.ContentType)
	if info.Ranges {
		header.Set("Accept-Ranges", "bytes")
	}
	if info.ETag != "" {
		header.Set("ETag", info.ETag)
	}
	if info.Modified != "" {
		header.Set("Last-Modified", info.Modified)
	}
}

// Serve a single byte range when a CDN ignores Range and returns the whole object.
func requestedRange(value string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(value, "bytes=") || size <= 0 {
		return 0, 0, false
	}
	left, right, ok := strings.Cut(strings.TrimPrefix(value, "bytes="), "-")
	if !ok {
		return 0, 0, false
	}
	if left == "" {
		count, err := strconv.ParseInt(right, 10, 64)
		return max(0, size-count), size - 1, err == nil && count > 0
	}
	first, err := strconv.ParseInt(left, 10, 64)
	if err != nil || first < 0 || first >= size {
		return 0, 0, false
	}
	last := size - 1
	if right != "" {
		value, err := strconv.ParseInt(right, 10, 64)
		if err != nil || value < first {
			return 0, 0, false
		}
		last = min(last, value)
	}
	return first, last, true
}

func (a *App) streamMedia(w http.ResponseWriter, r *http.Request, result *resolveResult) error {
	byteRange := r.Header.Get("Range")
	resp, err := a.openMedia(r.Context(), result.URL, byteRange)
	if err != nil {
		return errors.New("无法连接音频上游")
	}
	defer resp.Body.Close()
	if byteRange != "" && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		w.Header().Set("Content-Range", resp.Header.Get("Content-Range"))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return nil
	}
	body := bufio.NewReader(resp.Body)
	info, err := responseMediaInfo(resp, body, result.Media)
	if err != nil {
		return err
	}
	var stream io.Reader = body
	status, length := resp.StatusCode, resp.ContentLength
	contentRange := resp.Header.Get("Content-Range")
	if status == http.StatusOK && byteRange != "" && !strings.Contains(byteRange, ",") && length > 0 {
		first, last, ok := requestedRange(byteRange, length)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", length))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return nil
		}
		if first > 8<<20 {
			return errors.New("音频上游不支持该播放位置的随机读取")
		}
		if _, err := io.CopyN(io.Discard, body, first); err != nil {
			return errors.New("音频上游提前断开")
		}
		status = http.StatusPartialContent
		contentRange = fmt.Sprintf("bytes %d-%d/%d", first, last, length)
		length = last - first + 1
		stream = io.LimitReader(body, length)
	}
	mediaHeaders(w.Header(), info)
	if length >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", contentRange)
	}
	w.WriteHeader(status)
	// Response headers have been sent. A broken connection cannot be retried in place.
	_, _ = io.Copy(w, stream)
	return nil
}

type mediaTicket struct {
	userID  int64
	track   Track
	quality string
	expires time.Time
}

func (a *App) issueMediaTicket(userID int64, track *Track, quality string) string {
	token := randToken(24)
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	for key, value := range a.tickets {
		if time.Now().After(value.expires) || len(a.tickets) >= 2048 {
			delete(a.tickets, key)
		}
	}
	a.tickets[token] = mediaTicket{userID, *track, quality, time.Now().Add(12 * time.Hour)}
	return "/api/media/" + token
}

func (a *App) apiMedia(w http.ResponseWriter, r *http.Request) {
	user := a.requireUser(w, r)
	if user == nil {
		return
	}
	a.cacheMu.Lock()
	ticket, ok := a.tickets[r.PathValue("token")]
	a.cacheMu.Unlock()
	if !ok || user.ID != ticket.userID || time.Now().After(ticket.expires) {
		http.NotFound(w, r)
		return
	}
	a.serveOnline(w, r, &ticket.track, ticket.quality, false, false)
}

func (a *App) serveOnline(w http.ResponseWriter, r *http.Request, track *Track, quality string, redirect, enableTags bool) {
	result, err := a.resolveTrack(r.Context(), track, quality, 0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	setDurationHeader(w.Header(), track.Duration)
	stream := func(result *resolveResult) error {
		if enableTags && !redirect {
			if layout, ok := a.davMediaLayout(r.Context(), result, track); ok {
				return a.streamDAVMedia(w, r, result, layout)
			}
		}
		return a.streamMedia(w, r, result)
	}
	if r.Method == http.MethodHead {
		info := result.Media
		if enableTags && !redirect {
			if layout, ok := a.davMediaLayout(r.Context(), result, track); ok {
				info = layout.info
			}
		}
		mediaHead(w, info)
		return
	}
	if redirect {
		http.Redirect(w, r, result.URL, http.StatusFound)
		return
	}
	if err = stream(result); err == nil || r.Context().Err() != nil {
		return
	}
	a.invalidateLink(track, quality, result.URL)
	a.recordSourceResult(result.SourceID, false, 0, err.Error())
	// Prefer another source. With one source, refresh its URL once.
	result, err = a.resolveTrack(r.Context(), track, quality, result.SourceID)
	if err != nil || stream(result) != nil {
		http.Error(w, "音频链接暂不可用", http.StatusBadGateway)
	}
}
