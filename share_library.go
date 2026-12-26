package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// All file protocols use the same namespace and audio representation as WebDAV.
type musicShare struct{ app *App }

var shareSections = map[string]string{"在线歌单": "1", "本地音乐": "2", "收藏": "3"}

func shareName(n *davNode) string {
	name := sanitizeFilename(n.displayName)
	if n.isDir && n.playlistID > 0 {
		return fmt.Sprintf("%s (%d)", name, n.playlistID)
	}
	return name
}

func (s musicShare) resolve(name string, children bool) (*davNode, []*davNode, error) {
	if !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") {
		return nil, nil, fs.ErrInvalid
	}
	actual := "/dav/"
	if name != "." {
		parts := strings.Split(name, "/")
		section, ok := shareSections[parts[0]]
		if !ok {
			return nil, nil, fs.ErrNotExist
		}
		actual += section
		if section == "1" && len(parts) > 1 {
			mark := strings.LastIndex(parts[1], " (")
			if mark < 0 {
				return nil, nil, fs.ErrNotExist
			}
			suffix := parts[1][mark+2:]
			pid, err := strconv.ParseInt(strings.TrimSuffix(suffix, ")"), 10, 64)
			if err != nil || pid <= 0 || !strings.HasSuffix(suffix, ")") {
				return nil, nil, fs.ErrNotExist
			}
			actual += "/" + strconv.FormatInt(pid, 10)
			playlist, _, ok := s.app.davResolve(actual, false)
			if !ok || !strings.EqualFold(shareName(playlist), parts[1]) {
				return nil, nil, fs.ErrNotExist
			}
			parts = parts[1:]
		}
		if len(parts) > 1 {
			actual += "/" + strings.Join(parts[1:], "/")
		}
	}
	node, entries, ok := s.app.davResolve(actual, children)
	if !ok {
		return nil, nil, fs.ErrNotExist
	}
	return node, entries, nil
}

type shareInfo struct {
	name     string
	size     int64
	modified time.Time
	dir      bool
}

func (i shareInfo) Name() string { return i.name }
func (i shareInfo) Size() int64  { return i.size }
func (i shareInfo) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}
func (i shareInfo) ModTime() time.Time         { return i.modified }
func (i shareInfo) IsDir() bool                { return i.dir }
func (i shareInfo) Sys() any                   { return nil }
func (i shareInfo) Type() fs.FileMode          { return i.Mode().Type() }
func (i shareInfo) Info() (fs.FileInfo, error) { return i, nil }

func nodeShareInfo(n *davNode) shareInfo {
	return shareInfo{shareName(n), max(n.size, 0), n.modified, n.isDir}
}

func (s musicShare) ReadDir(name string) ([]fs.DirEntry, error) {
	node, children, err := s.resolve(name, true)
	if err != nil {
		return nil, err
	}
	if !node.isDir {
		return nil, fs.ErrInvalid
	}
	entries := make([]fs.DirEntry, 0, len(children))
	for _, child := range children {
		entries = append(entries, nodeShareInfo(child))
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

func (s musicShare) Stat(name string) (fs.FileInfo, error) {
	f, err := s.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

type shareHandle struct {
	*io.SectionReader
	info    fs.FileInfo
	closeFn func() error
}

type shareDirHandle struct {
	*shareHandle
	share   musicShare
	name    string
	entries []fs.DirEntry
	loaded  bool
}

func (d *shareDirHandle) ReadDir(n int) ([]fs.DirEntry, error) {
	if !d.loaded {
		entries, err := d.share.ReadDir(d.name)
		if err != nil {
			return nil, err
		}
		d.entries, d.loaded = entries, true
	}
	if n > 0 && len(d.entries) == 0 {
		return nil, io.EOF
	}
	count := len(d.entries)
	if n > 0 {
		count = min(n, count)
	}
	entries := d.entries[:count]
	d.entries = d.entries[count:]
	return entries, nil
}

func (f *shareHandle) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *shareHandle) Close() error {
	if f.closeFn != nil {
		return f.closeFn()
	}
	return nil
}

func newShareHandle(reader io.ReaderAt, info shareInfo, closeFn func() error) *shareHandle {
	return &shareHandle{io.NewSectionReader(reader, 0, info.size), info, closeFn}
}

func (s musicShare) Open(name string) (fs.File, error) {
	node, _, err := s.resolve(name, false)
	if err != nil {
		return nil, err
	}
	info := nodeShareInfo(node)
	if node.isDir {
		return &shareDirHandle{shareHandle: newShareHandle(bytes.NewReader(nil), info, nil), share: s, name: name}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 28*time.Second)
	defer cancel()
	if node.sidecar != "" {
		data, _ := s.app.davSidecarData(ctx, node)
		if len(data) == 0 {
			return nil, fs.ErrNotExist
		}
		info.size = int64(len(data))
		return newShareHandle(bytes.NewReader(data), info, nil), nil
	}
	if node.track.Mode == "local" {
		f, err := os.Open(node.track.LocalPath)
		if err != nil {
			return nil, fs.ErrNotExist
		}
		stat, err := f.Stat()
		if err != nil || !stat.Mode().IsRegular() {
			f.Close()
			return nil, fs.ErrNotExist
		}
		info.size = stat.Size()
		return newShareHandle(f, info, f.Close), nil
	}
	result, err := s.app.resolveTrack(ctx, node.track, s.app.trackQuality(node.track, ""), 0)
	if err != nil || result.Media.Size <= 0 {
		return nil, fmt.Errorf("在线音源暂时不可用")
	}
	layout, ok := s.app.davMediaLayout(ctx, result, node.track)
	var prefix []byte
	if ok {
		prefix = layout.loadPrefix()
		if len(prefix) != int(layout.prefixSize) {
			return nil, fmt.Errorf("无法读取音频标签")
		}
	} else {
		layout.info = result.Media
	}
	info.size = layout.info.Size
	return newShareHandle(&shareRemoteReader{app: s.app, result: result, prefix: prefix, skip: layout.skip, size: info.size}, info, nil), nil
}

type shareRemoteReader struct {
	app        *App
	result     *resolveResult
	prefix     []byte
	skip, size int64
	mu         sync.Mutex
	offset     int64
	buffer     []byte
}

func (r *shareRemoteReader) ReadAt(dst []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, fs.ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for len(dst) > 0 && offset < r.size {
		if offset < int64(len(r.prefix)) {
			copied := copy(dst, r.prefix[offset:])
			dst = dst[copied:]
			offset += int64(copied)
			n += copied
			continue
		}
		if offset < r.offset || offset >= r.offset+int64(len(r.buffer)) {
			if err := r.fill(offset); err != nil {
				return n, err
			}
		}
		copied := copy(dst, r.buffer[offset-r.offset:])
		dst = dst[copied:]
		offset += int64(copied)
		n += copied
	}
	if len(dst) > 0 {
		return n, io.EOF
	}
	return n, nil
}

func (r *shareRemoteReader) fill(offset int64) error {
	const window = 512 << 10
	start := offset - int64(len(r.prefix)) + r.skip
	end := min(r.result.Media.Size-1, start+window-1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := r.app.openMedia(ctx, r.result.URL, fmt.Sprintf("bytes=%d-%d", start, end))
	if err != nil {
		return fmt.Errorf("无法读取音频区间")
	}
	defer resp.Body.Close()
	want := fmt.Sprintf("bytes %d-%d/%d", start, end, r.result.Media.Size)
	switch {
	case resp.StatusCode == http.StatusPartialContent && resp.Header.Get("Content-Range") == want:
	case resp.StatusCode == http.StatusOK && start <= 8<<20:
		if _, err := io.CopyN(io.Discard, resp.Body, start); err != nil {
			return err
		}
	default:
		return fmt.Errorf("音源不支持该音频读取区间")
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return fmt.Errorf("音频上游未返回原始字节")
	}
	buf := make([]byte, end-start+1)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		return err
	}
	r.offset, r.buffer = offset, buf
	return nil
}

func sharePath(name string) string {
	if name == "/" {
		return "."
	}
	return strings.TrimPrefix(name, "/")
}

var _ fs.ReadDirFS = musicShare{}
var _ fs.StatFS = musicShare{}
