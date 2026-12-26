package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PlakarKorp/go-smb/client"
	"github.com/PlakarKorp/go-smb/ntlm"
	smb "github.com/PlakarKorp/go-smb/server"
	"github.com/PlakarKorp/go-smb/vfs/iofs"
	ftp "github.com/fclairamb/ftpserverlib"
	"github.com/pkg/sftp"
	"github.com/spf13/afero"
	"golang.org/x/crypto/ssh"
)

func TestSMBAndSFTPReadSameMusicLibrary(t *testing.T) {
	audio := silentMP3()
	var probes, invalid atomic.Int32
	upstream := httptest.NewServer(fixtureUpstream(audio, &probes, &invalid))
	defer upstream.Close()
	a := fixtureApp(t, upstream.URL, upstream.Client())
	files := musicShare{a}
	const audioPath = "在线歌单/网易云 测试 (1)/Silence.mp3"
	const lyricPath = "在线歌单/网易云 测试 (1)/Silence.lrc"
	const password = "fixture-share-only"
	if _, err := files.Open("在线歌单/../music.db"); err == nil {
		t.Fatal("invalid path accepted")
	}
	verify := func(t *testing.T, open func(string) (io.ReadCloser, error)) {
		t.Helper()
		lyrics, err := open(lyricPath)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(lyrics)
		lyrics.Close()
		if err != nil || !bytes.Contains(data, []byte("Five seconds")) {
			t.Fatalf("lyrics: %v", err)
		}
		track, err := open(audioPath)
		if err != nil {
			t.Fatal(err)
		}
		reader := track.(io.ReaderAt)
		tag := make([]byte, 10)
		if _, err := reader.ReadAt(tag, 0); err != nil || !bytes.HasPrefix(tag, []byte("ID3")) {
			t.Fatalf("tag range: %v", err)
		}
		span := make([]byte, 23)
		if _, err := reader.ReadAt(span, davMetadataBudget+23); err != nil || !bytes.Equal(span, audio[23:46]) {
			t.Fatalf("audio range: %v", err)
		}
		track.Close()
	}
	t.Run("SMB", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := &smb.Server{Name: "TUNEDAV", RequireSigning: true, Shares: []*smb.Share{{Name: "TuneDav", FS: iofs.New(files), ReadOnly: true, NoACL: true}}, Accounts: func(user, domain string) ([]byte, bool) { return ntlm.NTHash(password), user == "fixture" }}
		go server.Serve(listener)
		defer listener.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		defer server.Shutdown(ctx)
		dialer := &client.Dialer{Auth: &client.NTLM{User: "fixture", Password: password}}
		session, err := dialer.Dial(ctx, listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer session.Logoff(ctx)
		tree, err := session.Mount(ctx, "TuneDav")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tree.ReadDir(ctx, "在线歌单"); err != nil {
			t.Fatal(err)
		}
		verify(t, func(name string) (io.ReadCloser, error) { return tree.Open(ctx, name) })
		if f, err := tree.OpenFile(ctx, "write-test", os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Close()
			t.Fatal("write allowed")
		}
	})
	t.Run("SFTP", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		signer, err := shareSigner(filepath.Join(t.TempDir(), "key.pem"))
		if err != nil {
			t.Fatal(err)
		}
		config := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if meta.User() == "fixture" && string(pass) == password {
				return nil, nil
			}
			return nil, fs.ErrPermission
		}}
		config.AddHostKey(signer)
		go serveSFTP(listener, config, files)
		connection, err := ssh.Dial("tcp", listener.Addr().String(), &ssh.ClientConfig{User: "fixture", Auth: []ssh.AuthMethod{ssh.Password(password)}, HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()), Timeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		remote, err := sftp.NewClient(connection)
		if err != nil {
			t.Fatal(err)
		}
		defer remote.Close()
		if _, err := remote.ReadDir("/在线歌单"); err != nil {
			t.Fatal(err)
		}
		verify(t, func(name string) (io.ReadCloser, error) { return remote.Open("/" + name) })
		if f, err := remote.Create("/write-test"); err == nil {
			f.Close()
			t.Fatal("write allowed")
		}
	})
}

func TestFTPPassiveReadAndDenyWrite(t *testing.T) {
	var probes, invalid atomic.Int32
	upstream := httptest.NewServer(fixtureUpstream(silentMP3(), &probes, &invalid))
	defer upstream.Close()
	a := fixtureApp(t, upstream.URL, upstream.Client())
	driver := &shareFTP{a: a, files: shareFTPFS{afero.FromIOFS{FS: musicShare{a}}},
		validate: func(user string, password []byte) bool {
			return user == "fixture" && string(password) == "fixture-share-only"
		},
		settings: ftp.Settings{ListenAddr: "127.0.0.1:0", DisableActiveMode: true, ConnectionTimeout: 5}}
	server := ftp.NewFtpServer(driver)
	if err := server.Listen(); err != nil {
		t.Fatal(err)
	}
	go server.Serve()
	defer server.Stop()
	conn, err := net.DialTimeout("tcp", server.Addr(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(12 * time.Second))
	control := textproto.NewConn(conn)
	reply := func(code int) string {
		t.Helper()
		_, message, err := control.ReadResponse(code)
		if err != nil {
			t.Fatal(err)
		}
		return message
	}
	command := func(code int, line string) string {
		t.Helper()
		if err := control.PrintfLine("%s", line); err != nil {
			t.Fatal(err)
		}
		return reply(code)
	}
	reply(220)
	command(331, "USER fixture")
	command(230, "PASS fixture-share-only")
	command(250, "CWD 在线歌单/网易云 测试 (1)")
	command(200, "TYPE I")
	command(350, "REST 1")
	message := command(229, "EPSV")
	var port int
	if _, err := fmt.Sscanf(message[strings.Index(message, "("):], "(|||%d|)", &port); err != nil {
		t.Fatal(err)
	}
	dataConn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer dataConn.Close()
	dataConn.SetDeadline(time.Now().Add(5 * time.Second))
	command(150, "RETR Silence.lrc")
	data, err := io.ReadAll(dataConn)
	if err != nil || !bytes.HasPrefix(data, []byte("00:")) || !bytes.Contains(data, []byte("Five seconds")) {
		t.Fatalf("FTP resumed transfer: %q %v", data, err)
	}
	reply(226)
	command(550, "MKD denied")
}

func TestMountsReportConfiguredEndpoints(t *testing.T) {
	config := shareConfig{bind: "fd00::244", user: "music", smbPort: 445, ftpPort: 2121, ftpCert: "cert.pem", passiveFirst: 30000, passiveLast: 30019}
	mounts := config.mounts()
	if mounts[0].Address != "smb://[fd00::244]/TuneDav" || mounts[0].User != "music" ||
		mounts[1].Name != "FTPS（显式）" || mounts[1].Address != "ftp://[fd00::244]:2121/" || mounts[1].PassivePorts != "30000–30019" ||
		mounts[2].Address != "" || mounts[2].User != "" {
		t.Fatalf("unexpected mounts: %+v", mounts)
	}
}
