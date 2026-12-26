package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	smb "github.com/PlakarKorp/go-smb/server"
	"github.com/PlakarKorp/go-smb/vfs/iofs"
	ftp "github.com/fclairamb/ftpserverlib"
	"github.com/pkg/sftp"
	"github.com/spf13/afero"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"
)

type shareConfig struct {
	bind, user, ftpCert, ftpKey                           string
	smbPort, ftpPort, sftpPort, passiveFirst, passiveLast int
}

type mountInfo struct {
	Name         string `json:"name"`
	Address      string `json:"address,omitempty"`
	User         string `json:"user,omitempty"`
	PassivePorts string `json:"passive_ports,omitempty"`
}

func (c shareConfig) mounts() []mountInfo {
	mount := func(name, scheme, path string, port, defaultPort int) mountInfo {
		info := mountInfo{Name: name}
		if port == 0 {
			return info
		}
		host := net.JoinHostPort(c.bind, strconv.Itoa(port))
		if port == defaultPort {
			host = c.bind
			if strings.Contains(host, ":") {
				host = "[" + host + "]"
			}
		}
		info.Address = (&url.URL{Scheme: scheme, Host: host, Path: path}).String()
		info.User = c.user
		return info
	}
	ftp := mount("FTP", "ftp", "/", c.ftpPort, 21)
	if c.ftpPort != 0 {
		if c.ftpCert != "" {
			// Explicit FTPS uses the FTP control port and upgrades with AUTH TLS.
			ftp.Name = "FTPS（显式）"
		}
		ftp.PassivePorts = fmt.Sprintf("%d–%d", c.passiveFirst, c.passiveLast)
	}
	return []mountInfo{mount("SMB", "smb", "/TuneDav", c.smbPort, 445), ftp, mount("SFTP", "sftp", "/", c.sftpPort, 22)}
}

func (c *shareConfig) flags() {
	flag.StringVar(&c.bind, "share-bind", "", "只读曲库服务监听的局域网 IP")
	flag.StringVar(&c.user, "share-user", "tunedav", "只读曲库账号，密码由 TUNEDAV_SHARE_PASSWORD 指定")
	flag.IntVar(&c.smbPort, "smb-port", 0, "SMB2/3 端口，0 为关闭")
	flag.IntVar(&c.ftpPort, "ftp-port", 0, "FTP 或显式 FTPS 端口，0 为关闭")
	flag.IntVar(&c.sftpPort, "sftp-port", 0, "独立 SFTP 端口，0 为关闭")
	flag.IntVar(&c.passiveFirst, "ftp-passive-first", 30000, "FTP 被动端口起点")
	flag.IntVar(&c.passiveLast, "ftp-passive-last", 30019, "FTP 被动端口终点")
	flag.StringVar(&c.ftpCert, "ftp-cert", "", "显式 FTPS 的 PEM 证书")
	flag.StringVar(&c.ftpKey, "ftp-key", "", "显式 FTPS 的 PEM 私钥")
}

type runningShare struct {
	network *shareNetwork
	serve   func() error
}

func (a *App) prepareShare(protocol string, cfg shareSettings, options shareConfig) (*runningShare, error) {
	files := musicShare{a}
	valid := func(user string, pass []byte) bool {
		return strings.EqualFold(user, cfg.User) && bcrypt.CompareHashAndPassword(cfg.Secret, pass) == nil
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(cfg.Bind, strconv.Itoa(cfg.Port)))
	if err != nil {
		return nil, fmt.Errorf("无法监听 %s：%w", strings.ToUpper(protocol), err)
	}
	network := &shareNetwork{app: a, sockets: make(map[io.Closer]struct{})}
	listening := network.wrap(listener, true)
	run := &runningShare{network: network}
	ready := false
	defer func() {
		if !ready {
			network.close()
		}
	}()
	switch protocol {
	case "smb":
		if len(cfg.Secret) != 16 {
			return nil, errors.New("SMB 密码配置无效")
		}
		server := &smb.Server{Name: "TUNEDAV", RequireSigning: true,
			Shares:   []*smb.Share{{Name: "TuneDav", FS: iofs.New(files), ReadOnly: true, NoACL: true}},
			Accounts: func(user, domain string) ([]byte, bool) { return cfg.Secret, strings.EqualFold(user, cfg.User) }}
		run.serve = func() error {
			defer server.Close()
			return server.Serve(listening)
		}
	case "ftp":
		var tlsConfig *tls.Config
		if options.ftpCert != "" || options.ftpKey != "" {
			pair, err := tls.LoadX509KeyPair(options.ftpCert, options.ftpKey)
			if err != nil {
				return nil, fmt.Errorf("读取 FTPS 证书：%w", err)
			}
			tlsConfig = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		}
		public := ""
		if net.ParseIP(cfg.Bind).To4() != nil {
			public = cfg.Bind
		}
		driver := &shareFTP{files: shareFTPFS{afero.FromIOFS{FS: files}}, a: a, validate: valid, network: network, tls: tlsConfig, settings: ftp.Settings{
			Listener: listening, PublicHost: public, Banner: "TuneDav",
			PassiveTransferPortRange: &ftp.PortRange{Start: options.passiveFirst, End: options.passiveLast},
			DisableActiveMode:        true, DisableSite: true, DisableMFMT: true, DisableASCIIConversion: true, ConnectionTimeout: 15, IdleTimeout: 180,
		}}
		if tlsConfig != nil {
			driver.settings.TLSRequired = ftp.MandatoryEncryption
		}
		server := ftp.NewFtpServer(driver)
		if err := server.Listen(); err != nil {
			return nil, err
		}
		run.serve = func() error {
			defer server.Stop()
			return server.Serve()
		}
	case "sftp":
		signer, err := shareSigner(filepath.Join(a.dataDir, "share-sftp-host-key.pem"))
		if err != nil {
			return nil, err
		}
		config := &ssh.ServerConfig{MaxAuthTries: 4, PasswordCallback: func(meta ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if a.allowShareAuth(meta.RemoteAddr()) && valid(meta.User(), pass) {
				return nil, nil
			}
			return nil, fs.ErrPermission
		}}
		config.AddHostKey(signer)
		run.serve = func() error { return serveSFTP(listening, config, files) }
	default:
		return nil, fs.ErrInvalid
	}
	ready = true
	return run, nil
}

// A protocol owns its control and data sockets. Disabling it also ends existing sessions.
type shareNetwork struct {
	app     *App
	mu      sync.Mutex
	sockets map[io.Closer]struct{}
	closed  bool
}

func (n *shareNetwork) add(socket io.Closer) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return false
	}
	n.sockets[socket] = struct{}{}
	return true
}

func (n *shareNetwork) remove(socket io.Closer) {
	n.mu.Lock()
	delete(n.sockets, socket)
	n.mu.Unlock()
}

func (n *shareNetwork) close() {
	n.mu.Lock()
	n.closed = true
	sockets := n.sockets
	n.sockets = nil
	n.mu.Unlock()
	for socket := range sockets {
		_ = socket.Close()
	}
}

type shareListener struct {
	net.Listener
	network *shareNetwork
	control bool
}

func (n *shareNetwork) wrap(l net.Listener, control bool) *shareListener {
	wrapper := &shareListener{l, n, control}
	if !n.add(wrapper) {
		_ = l.Close()
	}
	return wrapper
}

func (l *shareListener) Close() error {
	l.network.remove(l)
	return l.Listener.Close()
}

func (l *shareListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
		a := l.network.app
		if !isLAN(ip) || !a.ipAllowed(ip) || l.control && !a.limiter.allow("share-connect:"+ip, 120) {
			_ = conn.Close()
			continue
		}
		tracked := &shareConnection{conn, l.network}
		if l.network.add(tracked) {
			return tracked, nil
		}
		_ = conn.Close()
		return nil, net.ErrClosed
	}
}

type shareConnection struct {
	net.Conn
	network *shareNetwork
}

func (c *shareConnection) Close() error {
	c.network.remove(c)
	return c.Conn.Close()
}

func (a *App) allowShareAuth(addr net.Addr) bool {
	ip, _, _ := net.SplitHostPort(addr.String())
	return a.limiter.allow("share-auth:"+ip, 30)
}

type shareFTP struct {
	files    shareFTPFS
	a        *App
	validate func(string, []byte) bool
	network  *shareNetwork
	tls      *tls.Config
	settings ftp.Settings
}

func (s *shareFTP) GetSettings() (*ftp.Settings, error) { return &s.settings, nil }
func (s *shareFTP) GetTLSConfig() (*tls.Config, error)  { return s.tls, nil }
func (s *shareFTP) ClientConnected(ftp.ClientContext) (string, error) {
	return "TuneDav read-only music library", nil
}
func (s *shareFTP) ClientDisconnected(ftp.ClientContext) {}
func (s *shareFTP) AuthUser(ctx ftp.ClientContext, user, pass string) (ftp.ClientDriver, error) {
	if !s.a.allowShareAuth(ctx.RemoteAddr()) {
		return nil, fs.ErrPermission
	}
	if s.validate != nil && s.validate(user, []byte(pass)) {
		return s.files, nil
	}
	return nil, fs.ErrPermission
}

func (s *shareFTP) WrapPassiveListener(listener net.Listener) (net.Listener, error) {
	if s.network == nil {
		return listener, nil
	}
	return s.network.wrap(listener, false), nil
}

type shareFTPFS struct{ afero.FromIOFS }

func (f shareFTPFS) Open(name string) (afero.File, error)  { return f.FromIOFS.Open(sharePath(name)) }
func (f shareFTPFS) Stat(name string) (fs.FileInfo, error) { return f.FromIOFS.Stat(sharePath(name)) }
func (f shareFTPFS) OpenFile(name string, flag int, mode fs.FileMode) (afero.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_APPEND|os.O_TRUNC) != 0 {
		return nil, fs.ErrPermission
	}
	return f.Open(name)
}

func shareSigner(filename string) (ssh.Signer, error) {
	data, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		block, err := ssh.MarshalPrivateKey(key, "TuneDav SFTP")
		if err != nil {
			return nil, err
		}
		data = pem.EncodeToMemory(block)
		file, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, err
		}
		_, writeErr := file.Write(data)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			os.Remove(filename)
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(data)
}

func serveSFTP(listener net.Listener, config *ssh.ServerConfig, files musicShare) error {
	slots := make(chan struct{}, 32)
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			conn.Close()
			continue
		}
		go func() { defer func() { <-slots }(); defer conn.Close(); handleSFTP(conn, config, files) }()
	}
}

func handleSFTP(raw net.Conn, config *ssh.ServerConfig, files musicShare) {
	_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
	conn, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = raw.SetDeadline(time.Time{})
	go ssh.DiscardRequests(requests)
	active := make(chan struct{}, 1)
	for channel := range channels {
		if channel.ChannelType() != "session" {
			channel.Reject(ssh.UnknownChannelType, "SFTP only")
			continue
		}
		select {
		case active <- struct{}{}:
		default:
			channel.Reject(ssh.ResourceShortage, "One SFTP session per connection")
			continue
		}
		stream, reqs, err := channel.Accept()
		if err != nil {
			<-active
			continue
		}
		go func() {
			defer func() { <-active }()
			defer stream.Close()
			for req := range reqs {
				var subsystem struct{ Name string }
				ok := req.Type == "subsystem" && ssh.Unmarshal(req.Payload, &subsystem) == nil && subsystem.Name == "sftp"
				req.Reply(ok, nil)
				if !ok {
					continue
				}
				go ssh.DiscardRequests(reqs)
				h := shareSFTP{files}
				server := sftp.NewRequestServer(stream, sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h})
				_ = server.Serve()
				_ = server.Close()
				return
			}
		}()
	}
}

type shareSFTP struct{ musicShare }

func (s shareSFTP) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	f, err := s.Open(sharePath(r.Filepath))
	if err != nil {
		return nil, err
	}
	if handle, ok := f.(*shareHandle); ok && !handle.info.IsDir() {
		return handle, nil
	}
	f.Close()
	return nil, fs.ErrInvalid
}
func (shareSFTP) Filewrite(*sftp.Request) (io.WriterAt, error) { return nil, fs.ErrPermission }
func (shareSFTP) Filecmd(*sftp.Request) error                  { return fs.ErrPermission }
func (s shareSFTP) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	name := sharePath(r.Filepath)
	switch r.Method {
	case "List":
		entries, err := s.ReadDir(name)
		if err != nil {
			return nil, err
		}
		out := make(shareSFTPList, 0, len(entries))
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil {
				out = append(out, info)
			}
		}
		return out, nil
	case "Stat":
		info, err := s.Stat(name)
		if err != nil {
			return nil, err
		}
		return shareSFTPList{info}, nil
	default:
		return nil, fs.ErrInvalid
	}
}

type shareSFTPList []fs.FileInfo

func (l shareSFTPList) ListAt(out []fs.FileInfo, offset int64) (int, error) {
	if offset < 0 {
		return 0, fs.ErrInvalid
	}
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(out, l[offset:])
	if n < len(out) {
		return n, io.EOF
	}
	return n, nil
}
