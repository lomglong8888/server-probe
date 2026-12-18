package master

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func adminRequest(t *testing.T, s *Server, path, body string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
	t.Helper()
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	r := httptest.NewRequest(method, "/api/admin/"+path, strings.NewReader(body))
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s: got %d (%s), want %d", path, w.Code, w.Body.String(), want)
	}
	return w
}

const testAccount = `{"username":"demo","password":"test-only"}`

func TestLoginLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testMaster(t, ":memory:")
		adminRequest(t, s, "setup", testAccount, nil, 200)
		fail := func() { adminRequest(t, s, "login", `{"username":"demo","password":"invalid"}`, nil, 401) }
		for i := 0; i < maxLoginFails-1; i++ {
			fail()
		}
		adminRequest(t, s, "login", testAccount, nil, 200)
		for i := 0; i < maxLoginFails; i++ {
			fail()
		}
		time.Sleep(loginLockTime - time.Second)
		adminRequest(t, s, "login", testAccount, nil, 429)
		time.Sleep(time.Second)
		adminRequest(t, s, "login", testAccount, nil, 200)
	})
}

func TestPasswordRevokesOtherSessions(t *testing.T) {
	s := testMaster(t, ":memory:")
	first := adminRequest(t, s, "setup", testAccount, nil, 200).Result().Cookies()[0]
	other := adminRequest(t, s, "login", testAccount, nil, 200).Result().Cookies()[0]
	adminRequest(t, s, "password", `{"old":"test-only","new":"updated-only"}`, first, 200)
	adminRequest(t, s, "servers", "", first, 200)
	adminRequest(t, s, "servers", "", other, 401)
	adminRequest(t, s, "login", testAccount, nil, 401)
	adminRequest(t, s, "login", `{"username":"demo","password":"updated-only"}`, nil, 200)
}

func TestCompactAdminList(t *testing.T) {
	s := testMaster(t, ":memory:")
	cookie := adminRequest(t, s, "setup", testAccount, nil, 200).Result().Cookies()[0]
	adminRequest(t, s, "servers", `{"id":"test"}`, cookie, 201)
	for _, path := range []string{"servers", "servers?compact=1"} {
		w := adminRequest(t, s, path, "", cookie, 200)
		var nodes []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &nodes); err != nil || len(nodes) != 1 || nodes[0]["id"] != "test" {
			t.Fatal(w.Body)
		}
		for _, k := range []string{"traffic", "cpu", "mem"} {
			if _, ok := nodes[0][k]; ok != (path == "servers") {
				t.Fatalf("%s %s: %v", path, k, nodes)
			}
		}
	}
}
