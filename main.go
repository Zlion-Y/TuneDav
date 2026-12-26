package main

import (
	"embed"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

func main() {
	bind := flag.String("bind", "", "监听地址")
	port := flag.Int("port", 18765, "监听端口")
	dataDir := flag.String("data", "./data", "数据目录")
	sourceDir := flag.String("sources-dir", "./sources", "首次启动时可选的本地音源脚本目录")
	printVersion := flag.Bool("version", false, "显示版本")
	var shares shareConfig
	updates := &updater{}
	shares.flags()
	updates.flags()
	flag.Parse()
	if *printVersion {
		fmt.Println(version)
		return
	}

	app, err := openApp(*dataDir)
	if err != nil {
		log.Fatalf("打开数据目录失败: %v", err)
	}
	app.bootstrap()
	if err := updates.initialize(*dataDir); err != nil {
		log.Printf("TuneDav 自更新不可用：%v", err)
		updates.key = nil
	}
	app.updater = updates
	if err := app.startShares(shares, *dataDir); err != nil {
		log.Fatalf("无法启动共享协议：%v", err)
	}
	app.shares = shares
	go app.bootstrapSources(*sourceDir)
	app.backgroundJobs()

	handler := app.routes()
	addr := net.JoinHostPort(*bind, strconv.Itoa(*port))
	log.Printf("TuneDav 正在监听 %s，WebDAV 路径 /dav/", addr)
	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	// WebDAV（/dav 与 /dav/ 都直接响应，不重定向）
	mux.HandleFunc("/dav", a.handleWebDAV)
	mux.HandleFunc("/dav/", a.handleWebDAV)
	// API
	mux.HandleFunc("POST /api/login", a.apiLogin)
	mux.HandleFunc("POST /api/logout", a.apiLogout)
	mux.HandleFunc("GET /api/me", a.apiMe)
	mux.HandleFunc("GET /api/update", a.apiUpdateStatus)
	mux.HandleFunc("POST /api/update/{source}", a.apiApplyUpdate)
	mux.HandleFunc("GET /api/discover", a.apiDiscovery)
	mux.HandleFunc("GET /api/discover/{platform}/{kind}/{id}", a.apiDiscoveryPlaylist)
	mux.HandleFunc("POST /api/settings", a.apiSettings)
	mux.HandleFunc("GET /api/playlists", a.apiPlaylists)
	mux.HandleFunc("POST /api/playlists/import", a.apiImportPlaylist)
	mux.HandleFunc("GET /api/playlists/{id}", a.apiPlaylistDetail)
	mux.HandleFunc("POST /api/playlists/{id}/{action}", a.apiPlaylistAction)
	mux.HandleFunc("GET /api/search", a.apiSearch)
	mux.HandleFunc("POST /api/play", a.apiPlay)
	mux.HandleFunc("GET /api/stream/{id}", a.apiStream)
	mux.HandleFunc("GET /api/media/{token}", a.apiMedia)
	mux.HandleFunc("GET /api/cover/{id}", a.apiCover)
	mux.HandleFunc("POST /api/lyric", a.apiLyric)
	mux.HandleFunc("POST /api/fav", a.apiFav)
	mux.HandleFunc("GET /api/favorites", a.apiFavorites)
	mux.HandleFunc("/api/local/dirs", a.apiLocalDirs)
	mux.HandleFunc("POST /api/local/dirs/{id}/{action}", a.apiLocalAction)
	mux.HandleFunc("GET /api/local/tracks", a.apiLocalTracks)
	mux.HandleFunc("GET /api/sources", a.apiSources)
	mux.HandleFunc("POST /api/sources/import", a.apiImportSource)
	mux.HandleFunc("POST /api/sources/check-all", a.apiCheckAllSources)
	mux.HandleFunc("GET /api/sources/check-all", a.apiCheckAllSources)
	mux.HandleFunc("POST /api/sources/{id}/{action}", a.apiSourceAction)
	mux.HandleFunc("/api/users", a.apiUsers)
	mux.HandleFunc("DELETE /api/users/{id}", a.apiUserDelete)
	mux.HandleFunc("POST /api/password", a.apiChangePassword)
	mux.HandleFunc("/api/ip-rules", a.apiIPRules)
	mux.HandleFunc("DELETE /api/ip-rules/{id}", a.apiIPRuleDelete)
	mux.HandleFunc("/api/audit", a.apiAudit)
	// 前端
	webRoot, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(webRoot)))

	return a.ipGuard(mux)
}

func (a *App) ipGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := a.clientIP(r)
		if !a.ipAllowed(ip) {
			a.audit(ip, "", "ip_blocked", r.Method+" "+r.URL.Path)
			http.Error(w, "403 Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// 首次启动创建管理员；可选音源目录由 bootstrapSources 处理。
func (a *App) bootstrap() {
	var userCount int
	a.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&userCount)
	if userCount == 0 {
		pass := os.Getenv("ADMIN_PASSWORD")
		if pass == "" {
			pass = randToken(6)
		}
		if err := a.createUser("admin", pass, "admin"); err == nil {
			fmt.Println("════════════════════════════════════════")
			fmt.Println(" 首次启动，已创建管理员账号")
			fmt.Println("  用户名: admin")
			fmt.Println("  初始密码:", pass)
			fmt.Println("  请登录后立即修改密码")
			fmt.Println("════════════════════════════════════════")
		}
	}
}

func (a *App) bootstrapSources(sourceDir string) {
	var sourceCount int
	a.db.QueryRow(`SELECT COUNT(*) FROM sources`).Scan(&sourceCount)
	if sourceCount == 0 {
		entries, _ := os.ReadDir(sourceDir)
		names := []string{}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".js") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			data, err := os.ReadFile(filepath.Join(sourceDir, name))
			if err != nil {
				continue
			}
			display := strings.TrimSuffix(name, ".js")
			if _, err := a.importSource("", string(data), "", false); err != nil {
				log.Printf("本地音源 %s 导入失败: %v", name, err)
			} else {
				log.Printf("本地音源已导入: %s", display)
			}
		}
	}
}
