package store

import (
	"testing"
	"time"

	"probe/internal/model"
)

func BenchmarkSave(b *testing.B) {
	s, err := Open(":memory:")
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	now := time.Now().Unix()
	_, err = s.db.Exec(`WITH RECURSIVE seq(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM seq WHERE i<17279)
	INSERT INTO samples SELECT 'demo',?-86400+5*i,10,30,33,120,60,0 FROM seq`, now)
	if err != nil {
		b.Fatal(err)
	}
	snap := model.Snapshot{ID: "demo"}
	b.ReportAllocs()
	for b.Loop() {
		now += 5
		parts := []TrafficSlice{{Day: time.Unix(now, 0).Format("2006-01-02"), Rx: 1000, Tx: 2000}}
		if err := s.Save(snap, model.Point{T: now, CPU: 10, Mem: 30}, parts); err != nil {
			b.Fatal(err)
		}
	}
}
