package master

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"probe/internal/model"
)

func testMaster(t *testing.T, path string) *Server {
	t.Helper()
	s, err := New(Options{DatabasePath: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func reportNet(t *testing.T, s *Server, net model.Net, want int) {
	t.Helper()
	b, err := json.Marshal(model.Snapshot{ID: "demo", Net: net})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/report", bytes.NewReader(b))
	req.Header.Set("X-Token", "test-key")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("report: got %d (%s), want %d", w.Code, w.Body.String(), want)
	}
}

func checkTotal(t *testing.T, s *Server, rx, tx uint64) {
	t.Helper()
	now := time.Now()
	got, err := s.db.TrafficForNode("demo", now)
	if err != nil || got.RxTotal != rx || got.TxTotal != tx {
		t.Fatalf("traffic: %+v, %v, want %d/%d", got, err, rx, tx)
	}
	all, err := s.db.TrafficAll(now.Format("2006-01-02"), now.Format("2006-01"))
	if err != nil || all["demo"] != got {
		t.Fatalf("state mismatch: %+v, %v", all, err)
	}
}

func TestReportRollbackAndRecovery(t *testing.T) {
	for _, table := range []string{"samples", "traffic_daily", "traffic_monthly", "traffic_total"} {
		t.Run(table, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nodes.db")
			s := testMaster(t, path)
			if err := s.db.CreateServer("demo", "Demo", "test-key"); err != nil {
				t.Fatal(err)
			}
			first := model.Net{RxBytes: 100, TxBytes: 200}
			next := model.Net{RxBytes: 600, TxBytes: 800}
			reportNet(t, s, first, 204)
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TRIGGER blocked BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT,'test'); END"); err != nil {
				t.Fatal(err)
			}
			reportNet(t, s, next, 500)
			if s.nodes["demo"].Snap.Net != first {
				t.Fatal("failed report changed in-memory baseline")
			}
			if pts, err := s.db.RecentHistory("demo"); err != nil || len(pts) != 1 {
				t.Fatalf("samples: %v %v", pts, err)
			}
			checkTotal(t, s, 0, 0)
			if _, err := db.Exec("DROP TRIGGER blocked"); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = testMaster(t, path)
			reportNet(t, s, next, 204)
			reportNet(t, s, next, 204)
			checkTotal(t, s, 500, 600)
		})
	}
}

func TestCounterRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes.db")
	s := testMaster(t, path)
	if err := s.db.CreateServer("demo", "Demo", "test-key"); err != nil {
		t.Fatal(err)
	}
	reportNet(t, s, model.Net{}, 204)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testMaster(t, path)
	reportNet(t, s, model.Net{RxBytes: 100, TxBytes: 200}, 204)
	checkTotal(t, s, 100, 200)
	// 旧版的空读数和新版的缺测标记都不能重置基准。
	reportNet(t, s, model.Net{}, 204)
	reportNet(t, s, model.Net{Unavailable: true, LastValid: 1}, 204)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testMaster(t, path)
	reportNet(t, s, model.Net{RxBytes: 110, TxBytes: 220, Scope: "a"}, 204)
	checkTotal(t, s, 110, 220)
	reportNet(t, s, model.Net{RxBytes: 1, TxBytes: 240, Scope: "a"}, 204)
	checkTotal(t, s, 110, 240)
	reportNet(t, s, model.Net{RxBytes: 1000, TxBytes: 4000, Scope: "b"}, 204)
	reportNet(t, s, model.Net{RxBytes: 1004, TxBytes: 4005, Scope: "b"}, 204)
	checkTotal(t, s, 114, 245)
}

func TestMissingNetworkAcrossMidnight(t *testing.T) {
	start := time.Date(2026, 11, 30, 23, 0, 0, 0, time.Local)
	prev := &nodeState{Snap: model.Snapshot{Net: model.Net{RxBytes: 10}}, LastSeen: start}
	missing := model.Snapshot{Net: model.Net{Unavailable: true}}
	midnight := start.Add(time.Hour)
	trafficDelta(prev, &missing, midnight)
	current := model.Snapshot{Net: model.Net{RxBytes: 110}}
	parts := trafficDelta(&nodeState{Snap: missing, LastSeen: midnight}, &current, midnight.Add(time.Hour))
	if len(parts) != 2 || parts[0].Rx != 50 || parts[1].Rx != 50 {
		t.Fatalf("split: %+v", parts)
	}
}

type checkStateWriter struct {
	*httptest.ResponseRecorder
	s *Server
	t *testing.T
}

func (w checkStateWriter) Write(b []byte) (int, error) {
	if !w.s.mu.TryLock() {
		w.t.Error("state lock held during response")
	} else {
		w.s.mu.Unlock()
	}
	return w.ResponseRecorder.Write(b)
}

func TestStateReleasesLockBeforeWriting(t *testing.T) {
	s := testMaster(t, ":memory:")
	w := checkStateWriter{httptest.NewRecorder(), s, t}
	s.handleState(w, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	if w.Code != 200 || w.Body.Len() == 0 {
		t.Fatalf("response: %d %v", w.Code, w.Body)
	}
}
