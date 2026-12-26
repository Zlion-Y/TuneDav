package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"unicode"

	"github.com/PlakarKorp/go-smb/ntlm"
	"golang.org/x/crypto/bcrypt"
)

var shareProtocols = []string{"smb", "ftp", "sftp"}

type shareSettings struct {
	Enabled    bool
	Bind, User string
	Port       int
	Secret     []byte
}

type shareManager struct {
	mu         sync.Mutex
	options    shareConfig
	configured map[string]shareSettings
	running    map[string]*runningShare
	failures   map[string]string
}

func newShareManager() *shareManager {
	return &shareManager{options: shareConfig{passiveFirst: 30000, passiveLast: 30019}, configured: make(map[string]shareSettings), running: make(map[string]*runningShare), failures: make(map[string]string)}
}

func shareSecret(protocol, password string) ([]byte, error) {
	if password == "" {
		return nil, errors.New("共享密码不能为空")
	}
	if protocol == "smb" {
		return ntlm.NTHash(password), nil
	}
	return bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
}

func suggestedShareIP() string {
	addresses, _ := net.InterfaceAddrs()
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err == nil && ip.To4() != nil && ip.IsPrivate() {
			return ip.String()
		}
	}
	return "127.0.0.1"
}

func (a *App) initializeShares(options shareConfig) {
	m := a.shares
	m.mu.Lock()
	defer m.mu.Unlock()
	m.options = options
	bind := options.bind
	if bind == "" {
		bind = suggestedShareIP()
	}
	user := options.user
	if user == "" {
		user = "tunedav"
	}
	defaults := []int{445, 2121, 2022}
	legacy := []int{options.smbPort, options.ftpPort, options.sftpPort}
	for i, protocol := range shareProtocols {
		cfg := shareSettings{Bind: bind, User: user, Port: defaults[i]}
		var stored shareSettings
		err := a.db.QueryRow(`SELECT enabled,bind,port,username,secret FROM share_settings WHERE protocol=?`, protocol).
			Scan(&stored.Enabled, &stored.Bind, &stored.Port, &stored.User, &stored.Secret)
		switch {
		case err == nil:
			cfg = stored
		case errors.Is(err, sql.ErrNoRows) && legacy[i] != 0:
			cfg.Enabled, cfg.Port = true, legacy[i]
			cfg.Secret, err = shareSecret(protocol, os.Getenv("TUNEDAV_SHARE_PASSWORD"))
			if err != nil {
				m.failures[protocol] = err.Error()
			}
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			log.Printf("读取 %s 挂载设置失败：%v", protocol, err)
			m.failures[protocol] = "无法读取保存的配置"
		}
		m.configured[protocol] = cfg
		if !cfg.Enabled || m.failures[protocol] != "" {
			continue
		}
		if err := validateShare(protocol, cfg, options); err != nil {
			m.failures[protocol] = err.Error()
			continue
		}
		service, err := a.prepareShare(protocol, cfg, options)
		if err != nil {
			m.failures[protocol] = err.Error()
			log.Printf("TuneDav %s 未启动：%v", protocol, err)
			continue
		}
		m.launch(protocol, service)
	}
}

func (m *shareManager) launch(protocol string, service *runningShare) {
	m.running[protocol] = service
	go func() {
		err := service.serve()
		service.network.close()
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.running[protocol] == service {
			delete(m.running, protocol)
			m.failures[protocol] = "监听已停止，请重试"
			log.Printf("TuneDav %s 监听已结束：%v", protocol, err)
		}
	}()
}

type shareMount struct {
	mountInfo
	Protocol       string `json:"protocol"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	Directory      string `json:"directory"`
	ConnectionMode string `json:"connection_mode,omitempty"`
	Enabled        bool   `json:"enabled"`
	Configured     bool   `json:"configured"`
	HasPassword    bool   `json:"has_password"`
	Error          string `json:"error,omitempty"`
}

func (m *shareManager) mounts() []shareMount {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]shareMount, 0, len(shareProtocols))
	for i, protocol := range shareProtocols {
		cfg := m.configured[protocol]
		if cfg.Port == 0 {
			cfg = shareSettings{Bind: "127.0.0.1", User: "tunedav", Port: []int{445, 2121, 2022}[i]}
		}
		options := m.options
		options.bind, options.user = cfg.Bind, cfg.User
		options.smbPort, options.ftpPort, options.sftpPort = cfg.Port, cfg.Port, cfg.Port
		mount := options.mounts()[i]
		active := m.running[protocol] != nil
		if !active {
			mount.Address = ""
		}
		row := shareMount{mountInfo: mount, Protocol: protocol, Host: cfg.Bind, Port: cfg.Port, Directory: "/", Enabled: active, Configured: cfg.Enabled, HasPassword: len(cfg.Secret) > 0, Error: m.failures[protocol]}
		switch protocol {
		case "smb":
			row.Directory = "TuneDav"
			row.ConnectionMode = "SMB2 / SMB3"
		case "ftp":
			row.ConnectionMode = "被动模式"
			if options.ftpCert != "" {
				row.ConnectionMode = "显式 FTP over TLS，使用被动模式"
			}
		case "sftp":
			row.ConnectionMode = "SFTP（SSH）"
		}
		out = append(out, row)
	}
	return out
}

func validateShare(protocol string, cfg shareSettings, options shareConfig) error {
	if net.ParseIP(cfg.Bind) == nil || !isLAN(cfg.Bind) || net.ParseIP(cfg.Bind).IsLinkLocalUnicast() && net.ParseIP(cfg.Bind).To4() == nil {
		return errors.New("请填写服务器的局域网 IP，例如 192.168.1.244")
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return errors.New("端口须在 1–65535 之间")
	}
	if len(cfg.User) == 0 || len(cfg.User) > 64 || strings.ContainsAny(cfg.User, `\/:@`) || strings.IndexFunc(cfg.User, unicode.IsControl) >= 0 {
		return errors.New("请填写有效的共享用户名")
	}
	if len(cfg.Secret) == 0 {
		return errors.New("首次启用时请设置共享密码")
	}
	if protocol == "ftp" && (options.passiveFirst < 1024 || options.passiveLast > 65535 || options.passiveFirst > options.passiveLast || cfg.Port >= options.passiveFirst && cfg.Port <= options.passiveLast) {
		return errors.New("FTP 控制端口必须与有效的被动端口范围分开")
	}
	return nil
}

type shareChange struct {
	Enabled  *bool  `json:"enabled"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
}

func (a *App) changeShare(protocol string, change shareChange) error {
	m := a.shares
	m.mu.Lock()
	defer m.mu.Unlock()
	cfg := m.configured[protocol]
	if !*change.Enabled && !cfg.Enabled && m.running[protocol] == nil {
		return nil
	}
	cfg.Enabled = *change.Enabled
	var service *runningShare
	if cfg.Enabled {
		if m.running[protocol] != nil {
			return errors.New("请先关闭当前共享，再修改连接设置")
		}
		cfg.Bind, cfg.Port, cfg.User = strings.TrimSpace(change.Host), change.Port, strings.TrimSpace(change.User)
		if change.Password != "" {
			if len(change.Password) < 8 || len(change.Password) > 72 || strings.IndexByte(change.Password, 0) >= 0 {
				return errors.New("共享密码须为 8–72 字节，不能含空字符")
			}
			secret, err := shareSecret(protocol, change.Password)
			if err != nil {
				return err
			}
			cfg.Secret = secret
		}
		if err := validateShare(protocol, cfg, m.options); err != nil {
			return err
		}
		var err error
		service, err = a.prepareShare(protocol, cfg, m.options)
		if err != nil {
			return err
		}
	}
	if _, err := a.db.Exec(`INSERT INTO share_settings(protocol,enabled,bind,port,username,secret) VALUES(?,?,?,?,?,?)
		ON CONFLICT(protocol) DO UPDATE SET enabled=excluded.enabled,bind=excluded.bind,port=excluded.port,username=excluded.username,secret=excluded.secret`,
		protocol, cfg.Enabled, cfg.Bind, cfg.Port, cfg.User, cfg.Secret); err != nil {
		if service != nil {
			service.network.close()
		}
		return errors.New("无法保存挂载配置")
	}
	m.configured[protocol] = cfg
	delete(m.failures, protocol)
	if service != nil {
		m.launch(protocol, service)
	} else if old := m.running[protocol]; old != nil {
		delete(m.running, protocol)
		old.network.close()
	}
	return nil
}

func (a *App) apiChangeShare(w http.ResponseWriter, r *http.Request) {
	user := a.requireAdmin(w, r)
	if user == nil {
		return
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		writeErr(w, 403, "拒绝跨站挂载请求")
		return
	}
	protocol := r.PathValue("protocol")
	if protocol != "smb" && protocol != "ftp" && protocol != "sftp" {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var change shareChange
	if readJSON(r, &change) != nil || change.Enabled == nil {
		writeErr(w, 400, "缺少有效的启用状态")
		return
	}
	if err := a.changeShare(protocol, change); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	a.audit(a.clientIP(r), user.Username, "share_setting", fmt.Sprintf("%s enabled=%t", protocol, *change.Enabled))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"mounts": a.shares.mounts()})
}
