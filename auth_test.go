package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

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
