package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image/jpeg"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxDAVFLACHeader = 1 << 20

type flacBlock struct {
	kind byte
	data []byte
}

type davFLACHeader struct {
	blocks []flacBlock
	size   int64
}

type davFLACState struct {
	once   sync.Once
	header atomic.Pointer[davFLACHeader]
}

func isDAVFLAC(info mediaInfo) bool {
	return info.Size > 0 && (info.ContentType == "audio/flac" || info.ContentType == "audio/x-flac")
}

func readDAVFLACHeader(input io.Reader) (*davFLACHeader, error) {
	var magic [4]byte
	if _, err := io.ReadFull(input, magic[:]); err != nil || string(magic[:]) != "fLaC" {
		return nil, fmt.Errorf("上游没有原生 FLAC 文件头")
	}
	header := &davFLACHeader{size: 4}
	for range 128 {
		var prefix [4]byte
		if _, err := io.ReadFull(input, prefix[:]); err != nil {
			return nil, err
		}
		kind := prefix[0] & 0x7f
		length := int64(prefix[1])<<16 | int64(prefix[2])<<8 | int64(prefix[3])
		header.size += 4 + length
		if header.size > maxDAVFLACHeader || kind == 127 || len(header.blocks) == 0 && (kind != 0 || length != 34) {
			return nil, fmt.Errorf("FLAC 元数据头不受支持")
		}
		if kind == 1 {
			if _, err := io.CopyN(io.Discard, input, length); err != nil {
				return nil, err
			}
		} else {
			data := make([]byte, length)
			if _, err := io.ReadFull(input, data); err != nil {
				return nil, err
			}
			header.blocks = append(header.blocks, flacBlock{kind, data})
		}
		if prefix[0]&0x80 != 0 {
			return header, nil
		}
	}
	return nil, fmt.Errorf("FLAC 元数据块过多")
}

func (a *App) prepareDAVFLAC(result *resolveResult) *davFLACHeader {
	state := result.davFLAC
	if state == nil {
		return nil
	}
	state.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		last := min(result.Media.Size, maxDAVFLACHeader) - 1
		resp, err := a.openMedia(ctx, result.URL, fmt.Sprintf("bytes=0-%d", last))
		if err != nil {
			return
		}
		defer resp.Body.Close()
		body := bufio.NewReader(resp.Body)
		info, err := responseMediaInfo(resp, body, result.Media)
		if err != nil || info.Size != result.Media.Size || !isDAVFLAC(info) {
			return
		}
		if resp.StatusCode == http.StatusPartialContent && !strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes 0-") {
			return
		}
		if header, err := readDAVFLACHeader(body); err == nil && header.size < info.Size {
			state.header.Store(header)
		}
	})
	return state.header.Load()
}

func readFLACComments(data []byte) []string {
	take := func() (uint32, bool) {
		if len(data) < 4 {
			return 0, false
		}
		n := binary.LittleEndian.Uint32(data)
		data = data[4:]
		return n, true
	}
	vendor, ok := take()
	if !ok || uint64(vendor) > uint64(len(data)) {
		return nil
	}
	data = data[vendor:]
	count, ok := take()
	if !ok || count > 32768 {
		return nil
	}
	var comments []string
	for range count {
		size, ok := take()
		if !ok || uint64(size) > uint64(len(data)) {
			return nil
		}
		comments = append(comments, string(data[:size]))
		data = data[size:]
	}
	return comments
}

func davFLACComments(track *Track, lyric string, original []string) []byte {
	fields := []struct{ key, text string }{{"TITLE", track.Name}, {"ARTIST", track.Artist}, {"ALBUM", track.Album}, {"LYRICS", lyric}}
	replaced := make(map[string]bool, len(fields))
	comments := make([]string, 0, len(original)+len(fields))
	for _, field := range fields {
		limit := 4 << 10
		if field.key == "LYRICS" {
			limit = 24 << 10
		}
		if value := strings.TrimSpace(field.text); value != "" && len(value) <= limit {
			comments = append(comments, field.key+"="+value)
			replaced[field.key] = true
		}
	}
	for _, existing := range original {
		key, _, ok := strings.Cut(existing, "=")
		if ok && !replaced[strings.ToUpper(key)] {
			comments = append(comments, existing)
		}
	}
	data := binary.LittleEndian.AppendUint32(nil, 7)
	data = append(data, "TuneDav"...)
	data = binary.LittleEndian.AppendUint32(data, uint32(len(comments)))
	for _, comment := range comments {
		data = binary.LittleEndian.AppendUint32(data, uint32(len(comment)))
		data = append(data, comment...)
	}
	return data
}

func davFLACPicture(cover []byte) []byte {
	info, err := jpeg.DecodeConfig(bytes.NewReader(cover))
	if err != nil {
		return nil
	}
	const mime = "image/jpeg"
	data := binary.BigEndian.AppendUint32(nil, 3) // front cover
	data = binary.BigEndian.AppendUint32(data, uint32(len(mime)))
	data = append(data, mime...)
	for _, value := range []uint32{0, uint32(info.Width), uint32(info.Height), 24, 0, uint32(len(cover))} {
		data = binary.BigEndian.AppendUint32(data, value)
	}
	return append(data, cover...)
}

func buildDAVFLACPrefix(header *davFLACHeader, track *Track, assets *davTagEntry) []byte {
	picture := davFLACPicture(assets.cover)
	var comments []string
	blocks := make([]flacBlock, 0, len(header.blocks)+3)
	for _, block := range header.blocks {
		if block.kind == 4 {
			comments = append(comments, readFLACComments(block.data)...)
			continue
		}
		if block.kind == 6 && len(picture) > 0 && len(block.data) >= 4 && binary.BigEndian.Uint32(block.data) == 3 {
			continue
		}
		blocks = append(blocks, block)
	}
	blocks = append(blocks, flacBlock{4, davFLACComments(track, assets.lyric, comments)})
	if len(picture) > 0 {
		blocks = append(blocks, flacBlock{6, picture})
	}
	size := int(header.size) + davMetadataBudget
	prefix := make([]byte, 4, size)
	copy(prefix, "fLaC")
	for _, block := range blocks {
		n := len(block.data)
		prefix = append(prefix, block.kind, byte(n>>16), byte(n>>8), byte(n))
		prefix = append(prefix, block.data...)
	}
	padding := size - len(prefix) - 4
	if padding < 0 {
		return nil
	}
	prefix = append(prefix, 0x81, byte(padding>>16), byte(padding>>8), byte(padding))
	return prefix[:len(prefix)+padding]
}
