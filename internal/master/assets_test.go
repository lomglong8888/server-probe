package master

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"probe/internal/model"
)

func requestAsset(t *testing.T, handler http.Handler, path, accept string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Accept-Encoding", accept)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("GET %s: %d", path, w.Code)
	}
	return w
}

func checkCompression(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	plain := requestAsset(t, h, path, "br, gzip;q=0")
	zipped := requestAsset(t, h, path, "br, gzip")
	if plain.Header().Get("Content-Encoding") != "" || zipped.Header().Get("Content-Encoding") != "gzip" || zipped.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("%s: %v / %v", path, plain.Header(), zipped.Header())
	}
	z, err := gzip.NewReader(zipped.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	data, err := io.ReadAll(z)
	if err != nil || !bytes.Equal(data, plain.Body.Bytes()) {
		t.Fatalf("gzip mismatch: %s: %v", path, err)
	}
	return plain
}

func TestVersionedAssets(t *testing.T) {
	h := assets()
	for _, page := range []string{"/", "/node?id=demo", "/admin"} {
		w := checkCompression(t, h, page)
		if w.Header().Get("Cache-Control") != "no-cache" {
			t.Fatal(page)
		}
		links := regexp.MustCompile(`(?:src|href)="(/[^"]+\.(?:js|css)\?v=[a-f0-9]+)"`).FindAllStringSubmatch(w.Body.String(), -1)
		if len(links) != 3 {
			t.Fatalf("%s: missing asset versions: %v", page, links)
		}
		for _, link := range links {
			asset := checkCompression(t, h, link[1])
			if !strings.Contains(asset.Header().Get("Cache-Control"), "immutable") {
				t.Fatal(link[1])
			}
		}
	}
	for _, path := range []string{"/app.js", "/app.js?v=old"} {
		if requestAsset(t, h, path, "").Header().Get("Cache-Control") != "no-cache" {
			t.Fatal(path)
		}
	}
}

func TestHistoryCompression(t *testing.T) {
	s := testMaster(t, filepath.Join(t.TempDir(), "history.db"))
	if err := s.db.CreateServer("demo", "Demo", "test-key"); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	const path = "/api/history?id=demo"
	if requestAsset(t, h, path, "gzip").Header().Get("Content-Encoding") != "" {
		t.Fatal("unexpected compression of empty history")
	}
	now := time.Now().Unix()
	for i := int64(40); i > 0; i-- {
		ts := now - i*5
		if err := s.db.Save(model.Snapshot{ID: "demo", Time: ts}, model.Point{T: ts, CPU: 25}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if checkCompression(t, h, path).Header().Get("Cache-Control") != "no-store" {
		t.Fatal("history must not be cached")
	}
}
