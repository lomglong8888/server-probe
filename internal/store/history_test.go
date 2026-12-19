package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"probe/internal/model"
)

func openHistoryDB(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func saveSample(t *testing.T, s *Store, id string, ts int64, value, temp float64) {
	t.Helper()
	err := s.Save(model.Snapshot{ID: id}, model.Point{
		T: ts, CPU: value, Mem: value + 1, Disk: value + 2,
		Rx: value * 10, Tx: value * 20, Temp: temp,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func readHistory(t *testing.T, s *Store, id string, from, to int64, limit int) []model.Point {
	t.Helper()
	points, err := s.History(t.Context(), id, from, to, limit)
	if err != nil {
		t.Fatal(err)
	}
	return points
}

func TestRollingHistory(t *testing.T) {
	s := openHistoryDB(t, ":memory:")
	base := time.Now().Truncate(time.Hour).Add(-25 * time.Hour).Unix()
	const day = 86400
	// 在同一小时内，分多次跨过 24 小时边界。
	saveSample(t, s, "web", base, 10, 0)
	saveSample(t, s, "web", base+60, 20, 50)
	saveSample(t, s, "web", base+120, 60, 60)
	saveSample(t, s, "web", base+day, 30, 40)
	saveSample(t, s, "web", base+day+60, 40, 42)
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM samples WHERE ts < ?", base+day).Scan(&count); err != nil || count != 2 {
		t.Fatalf("24h boundary: raw count = %d, err = %v", count, err)
	}
	saveSample(t, s, "web", base+day+121, 50, 43)
	points := readHistory(t, s, "web", base, base+day+121, 480)
	want := model.Point{T: base + 60, CPU: 30, Mem: 31, Disk: 32, Rx: 300, Tx: 600, Temp: 55, Hourly: true}
	if len(points) < 2 || points[0] != want || points[len(points)-1].Hourly {
		t.Fatalf("mixed history = %+v", points)
	}
	if pts := readHistory(t, s, "web", base+121, base+day+121, 480); len(pts) == 0 || pts[0].Hourly {
		t.Fatalf("recent history = %+v", pts)
	}
}

func TestHistoryUpgradeAndExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes.db")
	now := time.Now().UTC().Truncate(time.Hour)
	ts := func(hours int) int64 { return now.Add(time.Duration(hours) * time.Hour).Unix() }
	// 模拟升级前尚未裁剪的明细。
	old := openHistoryDB(t, path)
	saveSample(t, old, "a", ts(-2), 40, 0)
	// 直接写入旧明细，避免 Save 在准备测试数据时提前归档。
	_, err := old.db.Exec(`INSERT INTO samples(node_id, ts, cpu, mem, disk, rx, tx, temp) VALUES
		('a', ?, 99, 0, 0, 0, 0, 99),
		('a', ?, 10, 0, 0, 0, 0, 0),
		('a', ?, 20, 0, 0, 0, 0, 0),
		('a', ?, 60, 0, 0, 0, 0, 0)`, ts(-750), ts(-50), ts(-50)+20, ts(-49))
	if err != nil {
		t.Fatal(err)
	}
	saveSample(t, old, "b", ts(-49), 90, 80)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		s := openHistoryDB(t, path)
		points := readHistory(t, s, "a", ts(-800), ts(0), 2000)
		if len(points) != 3 || points[0].CPU != 15 || points[1].CPU != 60 || points[2].Hourly {
			t.Fatalf("restart %d: %+v", i, points)
		}
		// 查询大桶时按样本数加权，不能直接平均 15 与 60。
		avg := readHistory(t, s, "a", 0, ts(0), 1)
		if len(avg) != 1 || avg[0].CPU != 32.5 || avg[0].Temp != 0 {
			t.Fatalf("weighted: %+v", avg)
		}
		var n int
		if err := s.db.QueryRow("SELECT SUM(n) FROM samples_hourly WHERE node_id='a'").Scan(&n); err != nil || n != 3 {
			t.Fatalf("archived n = %d, err = %v", n, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	s := openHistoryDB(t, path)
	if err := s.CompactIdle(now.Add(26 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if pts := readHistory(t, s, "a", ts(-10), ts(0), 480); len(pts) != 1 || !pts[0].Hourly {
		t.Fatalf("idle node: %+v", pts)
	}
	if err := s.DeleteServer("a"); err != nil {
		t.Fatal(err)
	}
	if pts := readHistory(t, s, "a", ts(-800), ts(0), 480); len(pts) != 0 {
		t.Fatalf("deleted node: %+v", pts)
	}
	if pts := readHistory(t, s, "b", ts(-800), ts(0), 480); len(pts) != 1 || pts[0].CPU != 90 {
		t.Fatalf("other node: %+v", pts)
	}
	if err := s.CompactIdle(now.Add(31 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if pts := readHistory(t, s, "b", ts(-800), ts(0), 480); len(pts) != 0 {
		t.Fatalf("expired: %+v", pts)
	}
}

func TestArchiveRollback(t *testing.T) {
	s := openHistoryDB(t, ":memory:")
	now := time.Now().Unix()
	base := now - 25*3600
	saveSample(t, s, "test", base, 20, 50)
	if _, err := s.db.Exec(`CREATE TRIGGER fail_delete BEFORE DELETE ON samples
		BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(model.Snapshot{ID: "test"}, model.Point{T: now}, nil); err == nil {
		t.Fatal("expected cleanup failure")
	}
	pts := readHistory(t, s, "test", base, now, 480)
	if len(pts) != 1 || pts[0].Hourly || pts[0].CPU != 20 {
		t.Fatalf("partial write: %+v", pts)
	}
}

func TestRecentHistory(t *testing.T) {
	s := openHistoryDB(t, ":memory:")
	// 同一秒内的多次上报也应保持写入顺序。
	_, err := s.db.Exec(`WITH RECURSIVE seq(i) AS (
		VALUES(0) UNION ALL SELECT i+1 FROM seq WHERE i<721
	) INSERT INTO samples (node_id, ts, cpu, mem, disk, rx, tx, temp)
	SELECT 'a', 1000+i/2, 1, 2, 3, i, 5, 6 FROM seq`)
	if err != nil {
		t.Fatal(err)
	}
	points, err := s.RecentHistory("a")
	if err != nil || len(points) != 720 {
		t.Fatalf("count=%d, err=%v", len(points), err)
	}
	for i, p := range points {
		if p.Rx != float64(i+2) || p.Hourly {
			t.Fatalf("point %d: %+v", i, p)
		}
	}
	empty, err := s.RecentHistory("b")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty node: %v, err=%v", empty, err)
	}
}

func TestArchiveBatch(t *testing.T) {
	s := openHistoryDB(t, ":memory:")
	now := time.Now().Unix()
	saveSample(t, s, "a", now-86400, 10, 0)
	saveSample(t, s, "a", now, 20, 0)
	saveSample(t, s, "a", now+5, 30, 0)
	// 采样已提交，刚越过 24h 的记录留到下一批处理。
	if pts, err := s.RecentHistory("a"); err != nil || len(pts) != 3 || pts[2].CPU != 30 {
		t.Fatalf("before batch: %v, %v", pts, err)
	}
	saveSample(t, s, "a", now+60, 40, 0)
	pts := readHistory(t, s, "a", now-86400, now+60, 100000)
	if len(pts) != 4 || !pts[0].Hourly || pts[0].CPU != 10 || pts[1].Hourly {
		t.Fatalf("after batch: %v", pts)
	}
	if err := s.DeleteServer("a"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.lastCompact["a"]; ok {
		t.Fatal("deleted node kept archive state")
	}
}

func TestCanceledHistory(t *testing.T) {
	s := openHistoryDB(t, ":memory:")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.History(ctx, "demo", 1, 3601, 480); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query: %v", err)
	}
}
