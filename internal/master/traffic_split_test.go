package master

import (
	"testing"
	"time"
)

func TestSplitTrafficByDay(t *testing.T) {
	loc := time.Local
	cases := []struct {
		name     string
		prev     time.Time
		now      time.Time
		rx, tx   uint64
		wantDays []string
		wantRx   []uint64
		wantTx   []uint64
	}{
		{
			name: "跨天大计数仍精确到字节",
			prev: time.Date(2026, 12, 18, 23, 0, 0, 0, loc),
			now:  time.Date(2026, 12, 19, 1, 0, 0, 0, loc),
			rx:   1<<53 + 1, tx: 3,
			wantDays: []string{"2026-12-18", "2026-12-19"},
			wantRx:   []uint64{1<<52 + 1, 1 << 52},
			wantTx:   []uint64{2, 1},
		},
		{
			name:     "同一天短间隔",
			prev:     time.Date(2026, 12, 18, 10, 0, 0, 0, loc),
			now:      time.Date(2026, 12, 18, 10, 0, 5, 0, loc),
			rx:       500,
			tx:       100,
			wantDays: []string{"2026-12-18"},
			wantRx:   []uint64{500},
			wantTx:   []uint64{100},
		},
		{
			name:     "跨天按时间占比拆分",
			prev:     time.Date(2026, 12, 18, 22, 0, 0, 0, loc),
			now:      time.Date(2026, 12, 19, 8, 0, 0, 0, loc),
			rx:       1000,
			tx:       2000,
			wantDays: []string{"2026-12-18", "2026-12-19"},
			wantRx:   []uint64{200, 800},
			wantTx:   []uint64{400, 1600},
		},
		{
			name:     "跨月拆分",
			prev:     time.Date(2026, 11, 30, 22, 0, 0, 0, loc),
			now:      time.Date(2026, 12, 1, 2, 0, 0, 0, loc),
			rx:       400,
			tx:       4,
			wantDays: []string{"2026-11-30", "2026-12-01"},
			wantRx:   []uint64{200, 200},
			wantTx:   []uint64{2, 2},
		},
		{
			name:     "首次上报记为当天",
			prev:     time.Time{},
			now:      time.Date(2026, 12, 19, 3, 0, 0, 0, loc),
			rx:       777,
			tx:       888,
			wantDays: []string{"2026-12-19"},
			wantRx:   []uint64{777},
			wantTx:   []uint64{888},
		},
	}

	for _, c := range cases {
		got := splitTrafficByDay(c.prev, c.now, c.rx, c.tx)
		if len(got) != len(c.wantDays) {
			t.Fatalf("%s: 天数 = %d, 期望 %d (%+v)", c.name, len(got), len(c.wantDays), got)
		}
		var sumRx, sumTx uint64
		for i, p := range got {
			if p.Day != c.wantDays[i] || p.Rx != c.wantRx[i] || p.Tx != c.wantTx[i] {
				t.Fatalf("%s: 第 %d 项 = %+v, 期望 %s rx=%d tx=%d",
					c.name, i, p, c.wantDays[i], c.wantRx[i], c.wantTx[i])
			}
			sumRx += p.Rx
			sumTx += p.Tx
		}
		if sumRx != c.rx || sumTx != c.tx {
			t.Fatalf("%s: 拆分后总量 = %d/%d, 期望 %d/%d", c.name, sumRx, sumTx, c.rx, c.tx)
		}
	}
}

func TestSplitTrafficByDayLongGap(t *testing.T) {
	loc := time.Local
	prev := time.Date(2026, 11, 1, 0, 0, 0, 0, loc)
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, loc)
	got := splitTrafficByDay(prev, now, 40000, 20000)
	if len(got) != 40 {
		t.Fatalf("40 天区间应拆成 40 段，实际 %d 段", len(got))
	}
	var sumRx, sumTx uint64
	for _, p := range got {
		sumRx += p.Rx
		sumTx += p.Tx
	}
	if sumRx != 40000 || sumTx != 20000 {
		t.Fatalf("拆分后总量 = %d/%d, 期望 40000/20000", sumRx, sumTx)
	}
}
