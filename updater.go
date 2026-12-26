package main

import (
	"context"
	"crypto/ed25519"
	"debug/elf"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"tunedav/internal/updatepkg"
)

var version = "v0.1.1"
var defaultUpdateRepo string

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}$`)

type updater struct {
	repo, keyFile string
	key           ed25519.PublicKey
	mu            sync.Mutex
	pending       bool
}

func (u *updater) flags() {
	flag.StringVar(&u.repo, "update-repo", defaultUpdateRepo, "GitHub Releases 仓库，格式为 owner/repository")
	flag.StringVar(&u.keyFile, "update-key", "", "更新签名公钥文件，默认读取数据目录的 update.pub")
}

func (u *updater) initialize(dataDir string) error {
	if u.repo != "" && !repoPattern.MatchString(u.repo) {
		return errors.New("GitHub 更新仓库格式无效")
	}
	filename := u.keyFile
	if filename == "" {
		filename = filepath.Join(dataDir, "update.pub")
	}
	data, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) && u.keyFile == "" {
		data = []byte(defaultUpdateKey)
		err = nil
	}
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return errors.New("更新签名公钥格式无效")
	}
	u.key = key
	return nil
}

var defaultUpdateKey string

func (u *updater) enabled() bool {
	return runtime.GOOS == "linux" && len(u.key) == ed25519.PublicKeySize
}

type githubUpdate struct {
	Version    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

var updateHTTP = &http.Client{Timeout: 90 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
	host := r.URL.Hostname()
	if len(via) > 5 || r.URL.Scheme != "https" || r.URL.User != nil || (host != "github.com" && host != "api.github.com" && !strings.HasSuffix(host, ".githubusercontent.com")) {
		return errors.New("GitHub 更新下载重定向无效")
	}
	return nil
}}

func (u *updater) latest(ctx context.Context) (string, string, error) {
	if u.repo == "" {
		return "", "", errors.New("未配置 GitHub 更新仓库")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+u.repo+"/releases/latest", nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := updateHTTP.Do(req)
	if err != nil {
		return "", "", errors.New("无法访问 GitHub Releases")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("GitHub Releases 返回 HTTP %d", resp.StatusCode)
	}
	var release githubUpdate
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&release) != nil || release.Draft || release.Prerelease || !updatepkg.ValidVersion(release.Version) {
		return "", "", errors.New("GitHub 未返回有效的稳定版本")
	}
	if !updatepkg.Newer(release.Version, version) {
		return release.Version, "", nil
	}
	name := updatepkg.AssetName(runtime.GOOS, runtime.GOARCH)
	want := "/" + u.repo + "/releases/download/" + release.Version + "/" + name
	for _, asset := range release.Assets {
		address, err := url.Parse(asset.URL)
		if asset.Name == name && asset.Size > 0 && asset.Size <= updatepkg.MaxPackage && err == nil && address.Scheme == "https" && address.Host == "github.com" && address.User == nil && strings.EqualFold(address.Path, want) {
			return release.Version, address.String(), nil
		}
	}
	return release.Version, "", errors.New("该版本没有当前平台的更新包")
}

func (a *App) apiUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if a.requireAdmin(w, r) == nil {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	u := a.updater
	data := map[string]any{"version": version, "platform": runtime.GOOS + "/" + runtime.GOARCH, "enabled": u.enabled(), "repo": u.repo}
	if r.URL.Query().Get("check") == "1" {
		latest, asset, err := u.latest(r.Context())
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		data["latest"], data["available"] = latest, asset != ""
	}
	writeJSON(w, 200, data)
}

func (a *App) apiApplyUpdate(w http.ResponseWriter, r *http.Request) {
	user := a.requireAdmin(w, r)
	if user == nil {
		return
	}
	u := a.updater
	if !u.enabled() {
		writeErr(w, 403, "当前平台或公钥配置不支持自更新")
		return
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		writeErr(w, 403, "拒绝跨站更新请求")
		return
	}
	u.mu.Lock()
	if u.pending {
		u.mu.Unlock()
		writeErr(w, 409, "已有更新正在处理")
		return
	}
	u.pending = true
	u.mu.Unlock()
	applied := false
	defer func() {
		if !applied {
			u.mu.Lock()
			u.pending = false
			u.mu.Unlock()
		}
	}()
	var body io.Reader
	var expected string
	if r.PathValue("source") == "github" {
		var requested struct {
			Version string `json:"version"`
		}
		if readJSON(r, &requested) != nil || !updatepkg.ValidVersion(requested.Version) {
			writeErr(w, 400, "未选择更新版本")
			return
		}
		latest, address, err := u.latest(r.Context())
		if err != nil || address == "" || latest != requested.Version {
			writeErr(w, 409, "版本已变化或没有可用更新，请重新检查")
			return
		}
		expected = latest
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, address, nil)
		if err != nil {
			writeErr(w, 502, "无法建立下载请求")
			return
		}
		resp, err := updateHTTP.Do(req)
		if err != nil {
			writeErr(w, 502, "无法下载更新包")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || resp.ContentLength > updatepkg.MaxPackage {
			writeErr(w, 502, "GitHub 更新包下载失败")
			return
		}
		body = resp.Body
	} else if r.PathValue("source") == "upload" {
		if r.Header.Get("Content-Type") != "application/octet-stream" {
			writeErr(w, 415, "请选择签名更新包")
			return
		}
		body = http.MaxBytesReader(w, r.Body, updatepkg.MaxPackage)
	} else {
		http.NotFound(w, r)
		return
	}
	manifest, executable, err := u.install(body, expected)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	applied = true
	a.audit(a.clientIP(r), user.Username, "program_update", manifest.Version)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 202, map[string]string{"version": manifest.Version})
	_ = http.NewResponseController(w).Flush()
	go func() {
		time.Sleep(500 * time.Millisecond)
		if err := restartUpdatedProgram(executable); err != nil {
			log.Printf("TuneDav 已写入新版，自动重启失败：%v", err)
		}
	}()
}

func (u *updater) install(body io.Reader, expected string) (updatepkg.Manifest, string, error) {
	var manifest updatepkg.Manifest
	executable, err := os.Executable()
	if err != nil {
		return manifest, "", err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return manifest, "", err
	}
	info, err := os.Stat(executable)
	if err != nil || !info.Mode().IsRegular() {
		return manifest, "", errors.New("无法定位正在运行的程序")
	}
	folder := filepath.Dir(executable)
	archive, err := os.CreateTemp(folder, ".tunedav-update-*.zip")
	if err != nil {
		return manifest, "", errors.New("程序目录不可写")
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	size, err := io.Copy(archive, io.LimitReader(body, updatepkg.MaxPackage+1))
	if err != nil || size > updatepkg.MaxPackage {
		return manifest, "", errors.New("更新包读取失败或超过大小上限")
	}
	stage, err := os.CreateTemp(folder, ".tunedav-update-*")
	if err != nil {
		return manifest, "", err
	}
	defer os.Remove(stage.Name())
	defer stage.Close()
	manifest, err = updatepkg.Verify(archive, size, u.key, version, runtime.GOOS, runtime.GOARCH, expected, stage)
	if err != nil {
		return manifest, "", err
	}
	program, err := elf.NewFile(stage)
	arch := map[string]elf.Machine{"arm64": elf.EM_AARCH64, "amd64": elf.EM_X86_64}[runtime.GOARCH]
	if err != nil || arch == elf.EM_NONE || program.Machine != arch || (program.Type != elf.ET_EXEC && program.Type != elf.ET_DYN) {
		return manifest, "", errors.New("更新包内的 Linux 程序格式错误")
	}
	if err := errors.Join(stage.Chmod(info.Mode().Perm()), stage.Sync(), stage.Close()); err != nil {
		return manifest, "", err
	}
	backup := executable + ".previous"
	backupTemp, err := os.CreateTemp(folder, ".tunedav-previous-*")
	if err != nil {
		return manifest, "", err
	}
	defer os.Remove(backupTemp.Name())
	if err := backupTemp.Close(); err != nil {
		return manifest, "", err
	}
	if err := os.Remove(backupTemp.Name()); err != nil {
		return manifest, "", err
	}
	if err := os.Link(executable, backupTemp.Name()); err != nil {
		return manifest, "", errors.New("无法备份当前程序")
	}
	if err := os.Rename(backupTemp.Name(), backup); err != nil {
		return manifest, "", err
	}
	if err := os.Rename(stage.Name(), executable); err != nil {
		return manifest, "", err
	}
	return manifest, executable, nil
}
