package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestLocalIPv6Subnet(t *testing.T) {
	networks := []netip.Prefix{netip.MustParsePrefix("2001:db8:1:2::a/64"), netip.MustParsePrefix("2001:db8:3::/48")}
	for _, example := range []struct {
		ip   string
		want bool
	}{
		{"2001:db8:1:2::b", true},
		{"2001:db8:1:3::b", false},
		{"2001:db8:3::b", false},
		{"192.168.1.6", false},
	} {
		if got := matchesLocalIPv6(netip.MustParseAddr(example.ip), networks); got != example.want {
			t.Errorf("matchesLocalIPv6(%s) = %t, want %t", example.ip, got, example.want)
		}
	}
}

func TestForwardedClientIPRequiresLocalProxy(t *testing.T) {
	a, err := openApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.db.Close() })
	a.setSetting("trust_proxy", "1")
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Forwarded-For", "2001:db8:1:2::b")
	r.RemoteAddr = "[2001:db8:1:3::b]:1234"
	if got := a.clientIP(r); got != "2001:db8:1:3::b" {
		t.Errorf("direct client IP = %s", got)
	}
	r.RemoteAddr = "[::1]:1234"
	if got := a.clientIP(r); got != "2001:db8:1:2::b" {
		t.Errorf("proxied client IP = %s", got)
	}
}

func TestLogoutRevokesOnlyCurrentSession(t *testing.T) {
	a, err := openApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.db.Close() })
	if err := a.createUser("admin", fixturePassword, "admin"); err != nil {
		t.Fatal(err)
	}
	user := a.checkPassword("admin", fixturePassword)
	first, second := a.newSession(user), a.newSession(user)
	server := httptest.NewServer(a.routes())
	defer server.Close()
	response, _ := fixtureRequest(t, server.Client(), http.MethodPost, server.URL+"/api/logout", "", map[string]string{"Cookie": "session=" + first})
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("logout status: %d", response.StatusCode)
	}
	cookies := response.Cookies()
	if len(cookies) != 1 || cookies[0].Name != "session" || cookies[0].Path != "/" || cookies[0].MaxAge >= 0 {
		t.Fatal("session cookie was not expired")
	}
	for _, tc := range []struct {
		token string
		want  int
	}{{first, 401}, {second, 200}} {
		response, _ := fixtureRequest(t, server.Client(), http.MethodGet, server.URL+"/api/me", "", map[string]string{"Authorization": "Bearer " + tc.token})
		if response.StatusCode != tc.want {
			t.Fatalf("session status: %d, want %d", response.StatusCode, tc.want)
		}
	}
}
