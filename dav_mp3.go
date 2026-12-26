package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	davMetadataBudget = 224 << 10
	davCoverMaxBytes  = 152 << 10
	davCoverMaxEdge   = 768
	maxDAVTags        = 64
)

func canTagDAVMP3(info mediaInfo) bool {
	return info.Size > 0 && (info.ContentType == "audio/mpeg" || info.ContentType == "audio/mp3" || info.ContentType == "audio/x-mp3")
}

func appendID3Frame(tag []byte, id string, payload []byte) []byte {
	tag = append(tag, id...)
	tag = binary.BigEndian.AppendUint32(tag, uint32(len(payload)))
	tag = append(tag, 0, 0)
	return append(tag, payload...)
}

func appendID3Text(target []byte, text string, maxRunes int) []byte {
	text = strings.ReplaceAll(text, "\x00", "")
	runes := []rune(text)
	target = append(target, 0xff, 0xfe)
	for _, ch := range utf16.Encode(runes[:min(maxRunes, len(runes))]) {
		target = binary.LittleEndian.AppendUint16(target, ch)
	}
	return target
}

// A leading ID3v2.3 tag lets a client read independent fields from a small byte range.
// Padding keeps all audio offsets stable, including when optional assets are unavailable.
func buildDAVMP3Tag(track *Track, cover []byte, lyric string) []byte {
	tag := make([]byte, 10, davMetadataBudget)
	copy(tag, "ID3\x03")
	for _, field := range []struct{ id, text string }{
		{"TIT2", track.Name}, {"TPE1", track.Artist}, {"TALB", track.Album},
	} {
		text := strings.TrimSpace(field.text)
		if text == "" {
			continue
		}
		tag = appendID3Frame(tag, field.id, appendID3Text([]byte{1}, text, 1024))
	}
	if track.Duration > 0 {
		length := strconv.FormatInt(int64(track.Duration)*1000, 10)
		tag = appendID3Frame(tag, "TLEN", append([]byte{0}, length...))
	}
	if len(cover) > 0 && len(cover) <= davCoverMaxBytes {
		tag = appendID3Frame(tag, "APIC", append([]byte("\x00image/jpeg\x00\x03\x00"), cover...))
	}
	if lyric = strings.TrimSpace(lyric); lyric != "" {
		payload := appendID3Text([]byte{1, 'e', 'n', 'g', 0xff, 0xfe, 0, 0}, lyric, 6000)
		if len(tag)+10+len(payload) <= davMetadataBudget {
			tag = appendID3Frame(tag, "USLT", payload)
		}
	}
	tag = tag[:davMetadataBudget]
	for i, size := 9, len(tag)-10; i >= 6; i, size = i-1, size>>7 {
		tag[i] = byte(size & 0x7f)
	}
	return tag
}

func taggedMediaInfo(info mediaInfo) mediaInfo {
	info.Size += davMetadataBudget
	info.Ranges = true
	info.ETag = "" // The upstream ETag identifies different bytes.
	info.Modified = ""
	return info
}

type davTagKey struct {
	id                          int64
	title, artist, album, cover string
	duration                    int
}

type davTagEntry struct {
	done  chan struct{}
	cover []byte
	lyric string
	mp3   []byte
	exp   time.Time
}

func (a *App) davTrackAssets(ctx context.Context, track *Track) *davTagEntry {
	key := davTagKey{track.ID, track.Name, track.Artist, track.Album, track.Cover, track.Duration}
	a.davTagMu.Lock()
	entry := a.davTags[key]
	if entry == nil || (!entry.exp.IsZero() && time.Now().After(entry.exp)) {
		for k, previous := range a.davTags {
			if !previous.exp.IsZero() && (time.Now().After(previous.exp) || len(a.davTags) >= maxDAVTags) {
				delete(a.davTags, k)
			}
		}
		if len(a.davTags) >= maxDAVTags {
			a.davTagMu.Unlock()
			return &davTagEntry{mp3: buildDAVMP3Tag(track, nil, "")}
		}
		entry = &davTagEntry{done: make(chan struct{})}
		a.davTags[key] = entry
		go a.loadDAVTrackTag(*track, entry)
	}
	a.davTagMu.Unlock()
	select {
	case <-entry.done:
		return entry
	case <-ctx.Done():
		return nil
	}
}

func (a *App) loadDAVTrackTag(track Track, entry *davTagEntry) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	lyrics := make(chan string, 1)
	go func() { lyrics <- a.lyricFor(ctx, &track) }()
	data, _, coverURL := a.coverFor(&track)
	if len(data) == 0 && coverURL != "" {
		data = downloadCover(ctx, coverURL)
		if len(data) > 0 {
			file := filepath.Join(a.coverDir, strings.ReplaceAll(trackKey(&track), ":", "_")+".jpg")
			_ = os.WriteFile(file, data, 0o644)
		}
	}
	cover := davCoverThumbnail(data)
	lyric := <-lyrics
	a.davTagMu.Lock()
	defer a.davTagMu.Unlock()
	entry.cover, entry.lyric = cover, lyric
	entry.mp3 = buildDAVMP3Tag(&track, cover, lyric)
	entry.exp = time.Now().Add(4 * time.Minute)
	close(entry.done)
}

func davCoverThumbnail(data []byte) []byte {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || int64(config.Width)*int64(config.Height) > 20_000_000 {
		return nil
	}
	if format == "jpeg" && len(data) <= davCoverMaxBytes && max(config.Width, config.Height) <= davCoverMaxEdge {
		return data // Retain the original JPEG whenever it already fits.
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	for _, limit := range []int{davCoverMaxEdge, 576, 432} {
		longEdge := max(config.Width, config.Height, limit)
		width := max(1, config.Width*limit/longEdge)
		height := max(1, config.Height*limit/longEdge)
		var imageToEncode image.Image = img
		if width != config.Width || height != config.Height {
			imageToEncode = resampleDAVCover(img, width, height)
		}
		for _, quality := range []int{90, 82, 74} {
			var encoded bytes.Buffer
			if err := jpeg.Encode(&encoded, imageToEncode, &jpeg.Options{Quality: quality}); err == nil && encoded.Len() <= davCoverMaxBytes {
				return encoded.Bytes()
			}
		}
	}
	return nil
}

func resampleDAVCover(source image.Image, width, height int) *image.RGBA {
	bounds := source.Bounds()
	result := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		top := bounds.Min.Y + y*bounds.Dy()/height
		bottom := bounds.Min.Y + (y+1)*bounds.Dy()/height
		for x := range width {
			left := bounds.Min.X + x*bounds.Dx()/width
			right := bounds.Min.X + (x+1)*bounds.Dx()/width
			var red, green, blue uint64
			for sy := top; sy < bottom; sy++ {
				for sx := left; sx < right; sx++ {
					r, g, b, _ := source.At(sx, sy).RGBA()
					red += uint64(r)
					green += uint64(g)
					blue += uint64(b)
				}
			}
			divisor := uint64((bottom-top)*(right-left)) * 257
			result.SetRGBA(x, y, color.RGBA{R: byte(red / divisor), G: byte(green / divisor), B: byte(blue / divisor), A: 255})
		}
	}
	return result
}

type davMediaLayout struct {
	info       mediaInfo
	prefixSize int64
	skip       int64
	loadPrefix func() []byte
}

func (a *App) davMediaLayout(ctx context.Context, result *resolveResult, track *Track) (davMediaLayout, bool) {
	if canTagDAVMP3(result.Media) {
		return davMediaLayout{info: taggedMediaInfo(result.Media), prefixSize: davMetadataBudget, loadPrefix: func() []byte {
			if assets := a.davTrackAssets(ctx, track); assets != nil {
				return assets.mp3
			}
			return nil
		}}, true
	}
	if header := a.prepareDAVFLAC(result); header != nil {
		return davMediaLayout{info: taggedMediaInfo(result.Media), prefixSize: header.size + davMetadataBudget, skip: header.size, loadPrefix: func() []byte {
			if assets := a.davTrackAssets(ctx, track); assets != nil {
				return buildDAVFLACPrefix(header, track, assets)
			}
			return nil
		}}, true
	}
	return davMediaLayout{}, false
}

func (a *App) streamDAVMedia(w http.ResponseWriter, r *http.Request, result *resolveResult, layout davMediaLayout) error {
	info, prefix := layout.info, layout.prefixSize
	first, last := int64(0), info.Size-1
	status := http.StatusOK
	if byteRange := r.Header.Get("Range"); strings.HasPrefix(byteRange, "bytes=") &&
		!strings.Contains(byteRange, ",") && r.Header.Get("If-Range") == "" {
		var ok bool
		first, last, ok = requestedRange(byteRange, info.Size)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return nil
		}
		status = http.StatusPartialContent
	}
	var tag []byte
	if first < prefix {
		tag = layout.loadPrefix()
		if int64(len(tag)) != prefix {
			return errors.New("无法构建音频元数据头")
		}
	}

	var original io.Reader
	if last >= prefix {
		start, end := layout.skip+max(0, first-prefix), layout.skip+last-prefix
		upstreamRange := ""
		if status == http.StatusPartialContent || layout.skip > 0 {
			upstreamRange = fmt.Sprintf("bytes=%d-%d", start, end)
		}
		resp, err := a.openMedia(r.Context(), result.URL, upstreamRange)
		if err != nil {
			return errors.New("无法连接音频上游")
		}
		defer resp.Body.Close()
		body := bufio.NewReader(resp.Body)
		upstream, err := responseMediaInfo(resp, body, result.Media)
		if err != nil {
			return err
		}
		if upstream.Size >= 0 && upstream.Size != result.Media.Size || upstream.ContentType != result.Media.ContentType {
			return errors.New("音源格式或大小已变化")
		}
		if resp.StatusCode == http.StatusPartialContent {
			want := fmt.Sprintf("bytes %d-%d/%d", start, end, result.Media.Size)
			if resp.Header.Get("Content-Range") != want {
				return errors.New("音频上游 Range 响应与请求不符")
			}
		} else if start > 0 {
			if start > 8<<20 {
				return errors.New("音频上游不支持该播放位置的随机读取")
			}
			if _, err := io.CopyN(io.Discard, body, start); err != nil {
				return errors.New("音频上游提前断开")
			}
		}
		original = io.LimitReader(body, end-start+1)
	}
	mediaHeaders(w.Header(), info)
	w.Header().Set("Content-Length", strconv.FormatInt(last-first+1, 10))
	if status == http.StatusPartialContent {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, info.Size))
	}
	w.WriteHeader(status)
	if first < prefix {
		if _, err := w.Write(tag[first:min(prefix, last+1)]); err != nil {
			return nil
		}
	}
	if original != nil {
		_, _ = io.Copy(w, original)
	}
	return nil
}
