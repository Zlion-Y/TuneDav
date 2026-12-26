package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestManagedSharesListenStopAndPersist(t *testing.T) {
	dataDir := t.TempDir()
	a, err := openApp(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.db.Close()
	options := shareConfig{passiveFirst: 30000, passiveLast: 30019}
	a.initializeShares(options)
	stop := func(manager *shareManager) {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		for protocol, service := range manager.running {
			delete(manager.running, protocol)
			service.network.close()
		}
	}
	defer stop(a.shares)
	if err := a.createUser("admin", fixturePassword, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := a.createUser("reader", fixturePassword, "read"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(a.routes())
	defer server.Close()
	admin := map[string]string{"Authorization": "Bearer " + a.newSession(a.checkPassword("admin", fixturePassword))}
	reader := map[string]string{"Authorization": "Bearer " + a.newSession(a.checkPassword("reader", fixturePassword))}
	post := func(protocol, body string, headers map[string]string) (int, []byte) {
		t.Helper()
		r, bodyBytes := fixtureRequest(t, server.Client(), "POST", server.URL+"/api/mounts/"+protocol, body, headers)
		return r.StatusCode, bodyBytes
	}
	if code, _ := post("smb", `{"enabled":false}`, reader); code != 403 {
		t.Fatalf("non-admin status: %d", code)
	}
	var lastPort int
	for _, protocol := range shareProtocols {
		named, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := named.Addr().(*net.TCPAddr).Port
		address := named.Addr().String()
		payload, _ := json.Marshal(shareChange{Enabled: new(true), Host: "127.0.0.1", Port: port, User: "music", Password: "fixture-share-only"})
		if code, _ := post(protocol, string(payload), admin); code != 400 {
			t.Fatalf("%s occupied port status: %d", protocol, code)
		}
		named.Close()
		if code, body := post(protocol, string(payload), admin); code != 200 || !bytes.Contains(body, []byte(address)) || bytes.Contains(body, []byte("fixture-share-only")) {
			t.Fatalf("%s enable: %d %s", protocol, code, body)
		}
		conn, err := net.DialTimeout("tcp", address, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if code, _ := post(protocol, `{"enabled":false}`, admin); code != 200 {
			conn.Close()
			t.Fatalf("%s disable: %d", protocol, code)
		}
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = io.Copy(io.Discard, conn)
		conn.Close()
		if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
			t.Fatalf("%s client stayed connected", protocol)
		}
		if conn, err := net.DialTimeout("tcp", address, time.Second); err == nil {
			conn.Close()
			t.Fatalf("%s port stayed open", protocol)
		}
		lastPort = port
	}
	// Re-enable with the saved password, then simulate a process restart.
	payload := `{"enabled":true,"host":"127.0.0.1","port":` + strconv.Itoa(lastPort) + `,"user":"music"}`
	if code, _ := post("sftp", payload, admin); code != 200 {
		t.Fatalf("re-enable: %d", code)
	}
	stop(a.shares)
	restarted, err := openApp(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.db.Close()
	restarted.initializeShares(options)
	defer stop(restarted.shares)
	mounts := restarted.shares.mounts()
	if mounts[0].Enabled || mounts[1].Enabled || !mounts[2].Enabled || !strings.HasSuffix(mounts[2].Address, ":"+strconv.Itoa(lastPort)+"/") || !mounts[2].HasPassword {
		t.Fatalf("restored mounts: %+v", mounts)
	}
}
