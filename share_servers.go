package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/PlakarKorp/go-smb/ntlm"
	smb "github.com/PlakarKorp/go-smb/server"
	"github.com/PlakarKorp/go-smb/vfs/iofs"
	ftp "github.com/fclairamb/ftpserverlib"
	"github.com/pkg/sftp"
	"github.com/spf13/afero"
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

type shareCredentials struct {
	username string
	password [32]byte
}

func (c shareCredentials) valid(username, password string) bool {
	sum := sha256.Sum256([]byte(password))
	return strings.EqualFold(username, c.username) && subtle.ConstantTimeCompare(sum[:], c.password[:]) == 1
}

func (a *App) startShares(c shareConfig, dataDir string) error {
	if c.smbPort == 0 && c.ftpPort == 0 && c.sftpPort == 0 {
		return nil
	}
	if net.ParseIP(c.bind) == nil || !isLAN(c.bind) {
		return errors.New("请用 -share-bind 指定一个局域网或回环 IP")
	}
	password := os.Getenv("TUNEDAV_SHARE_PASSWORD")
	if strings.TrimSpace(c.user) == "" || password == "" {
		return errors.New("共享需要配置账号和 TUNEDAV_SHARE_PASSWORD")
	}
	credentials := shareCredentials{c.user, sha256.Sum256([]byte(password))}
	files := musicShare{a}
	var tlsConfig *tls.Config
	if c.ftpPort != 0 {
		if c.passiveFirst < 1024 || c.passiveLast > 65535 || c.passiveFirst > c.passiveLast {
			return errors.New("无效的 FTP 被动端口范围")
		}
		if c.ftpCert != "" || c.ftpKey != "" {
			pair, err := tls.LoadX509KeyPair(c.ftpCert, c.ftpKey)
			if err != nil {
				return fmt.Errorf("读取 FTPS 证书：%w", err)
			}
			tlsConfig = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		}
	}
	var sshConfig *ssh.ServerConfig
	if c.sftpPort != 0 {
		signer, err := shareSigner(filepath.Join(dataDir, "share-sftp-host-key.pem"))
		if err != nil {
			return err
		}
		sshConfig = &ssh.ServerConfig{MaxAuthTries: 4, PasswordCallback: func(meta ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if a.allowShareAuth(meta.RemoteAddr()) && credentials.valid(meta.User(), string(pass)) {
				return nil, nil
			}
			return nil, fs.ErrPermission
		}}
		sshConfig.AddHostKey(signer)
	}
	type service struct {
		name  string
		port  int
		serve func(net.Listener) error
	}
	var services []service
	if c.smbPort != 0 {
		hash := ntlm.NTHash(password)
		server := &smb.Server{Name: "TUNEDAV", RequireSigning: true, Shares: []*smb.Share{{Name: "TuneDav", FS: iofs.New(files), ReadOnly: true, NoACL: true}}, Accounts: func(user, domain string) ([]byte, bool) {
			if strings.EqualFold(user, c.user) {
				return hash, true
			}
			return nil, false
		}}
		services = append(services, service{"SMB", c.smbPort, server.Serve})
	}
	if c.ftpPort != 0 {
		services = append(services, service{"FTP", c.ftpPort, func(listener net.Listener) error {
			driver := &shareFTP{files: shareFTPFS{afero.FromIOFS{FS: files}}, a: a, credentials: credentials, tls: tlsConfig, settings: ftp.Settings{
				Listener: listener, PublicHost: c.bind, Banner: "TuneDav", PassiveTransferPortRange: &ftp.PortRange{Start: c.passiveFirst, End: c.passiveLast},
				DisableActiveMode: true, DisableSite: true, DisableMFMT: true, DisableASCIIConversion: true, ConnectionTimeout: 15, IdleTimeout: 180,
			}}
			if tlsConfig != nil {
				driver.settings.TLSRequired = ftp.MandatoryEncryption
			}
			return ftp.NewFtpServer(driver).ListenAndServe()
		}})
	}
	if c.sftpPort != 0 {
		services = append(services, service{"SFTP", c.sftpPort, func(listener net.Listener) error { return serveSFTP(listener, sshConfig, files) }})
	}
	listeners := make([]net.Listener, 0, len(services))
	for _, svc := range services {
		if svc.port < 1 || svc.port > 65535 {
			for _, l := range listeners {
				l.Close()
			}
			return fmt.Errorf("无效的 %s 端口", svc.name)
		}
		l, err := net.Listen("tcp", net.JoinHostPort(c.bind, strconv.Itoa(svc.port)))
		if err != nil {
			for _, l := range listeners {
				l.Close()
			}
			return fmt.Errorf("启动 %s：%w", svc.name, err)
		}
		listeners = append(listeners, shareListener{l, a})
	}
	for i, listener := range listeners {
		svc := services[i]
		log.Printf("TuneDav %s 只读曲库：%s", svc.name, listener.Addr())
		go func() {
			if err := svc.serve(listener); err != nil && !errors.Is(err, net.ErrClosed) {
				log.Printf("TuneDav %s：%v", svc.name, err)
			}
		}()
	}
	return nil
}

type shareListener struct {
	net.Listener
	a *App
}

func (l shareListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ip, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
		if isLAN(ip) && l.a.ipAllowed(ip) && l.a.limiter.allow("share-connect:"+ip, 120) {
			return conn, nil
		}
		conn.Close()
	}
}

func (a *App) allowShareAuth(addr net.Addr) bool {
	ip, _, _ := net.SplitHostPort(addr.String())
	return a.limiter.allow("share-auth:"+ip, 30)
}

type shareFTP struct {
	files       shareFTPFS
	a           *App
	credentials shareCredentials
	tls         *tls.Config
	settings    ftp.Settings
}

func (s *shareFTP) GetSettings() (*ftp.Settings, error) { return &s.settings, nil }
func (s *shareFTP) GetTLSConfig() (*tls.Config, error)  { return s.tls, nil }
func (s *shareFTP) ClientConnected(ftp.ClientContext) (string, error) {
	return "TuneDav read-only music library", nil
}
func (s *shareFTP) ClientDisconnected(ftp.ClientContext) {}
func (s *shareFTP) AuthUser(ctx ftp.ClientContext, user, pass string) (ftp.ClientDriver, error) {
	if s.a.allowShareAuth(ctx.RemoteAddr()) && s.credentials.valid(user, pass) {
		return s.files, nil
	}
	return nil, fs.ErrPermission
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
