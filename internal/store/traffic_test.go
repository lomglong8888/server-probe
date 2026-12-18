package store

import (
	"testing"
	"testing/synctest"
	"time"

	"probe/internal/model"
)

func TestMonthlyBoundaries(t *testing.T) {
	for _, tc := range []struct {
		date   string
		months int
		want   string
	}{
		{"2026-03-31", 12, "2025-04"},
		{"2026-03-31", 2, "2026-02"},
		{"2024-02-29", 1, "2024-02"},
		{"2025-01-31", 12, "2024-02"},
	} {
		now, err := time.Parse("2006-01-02", tc.date)
		if err != nil {
			t.Fatal(err)
		}
		if got := monthStart(now, tc.months); got != tc.want {
			t.Fatalf("%v: %s", tc, got)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Date(2026, 3, 31, 12, 0, 0, 0, time.Local).Sub(time.Now()))
		s := openHistoryDB(t, ":memory:")
		parts := []TrafficSlice{{Day: "2025-03-31", Rx: 10}, {Day: "2025-04-01", Rx: 20}, {Day: "2026-03-31", Rx: 30}}
		if err := s.Save(model.Snapshot{ID: "n"}, model.Point{T: time.Now().Unix()}, parts); err != nil {
			t.Fatal(err)
		}
		got, err := s.TrafficMonthly("n", 12)
		if err != nil || len(got) != 2 || got[0].Month != "2025-04" || got[0].Rx != 20 {
			t.Fatalf("%+v %v", got, err)
		}
	})
}

func TestAveragesOnlyRegisteredRecentSamples(t *testing.T) {
	s := openHistoryDB(t, ":memory:")
	if err := s.CreateServer("n", "node", "key"); err != nil {
		t.Fatal(err)
	}
	saveSample(t, s, "n", 10, 100, 0)
	saveSample(t, s, "n", 20, 10, 0)
	saveSample(t, s, "n", 30, 20, 0)
	saveSample(t, s, "removed", 30, 80, 0)
	got, err := s.AveragesAll(20)
	if err != nil || len(got) != 1 || got["n"] != (model.Averages{CPU: 15, Mem: 16, Disk: 17}) {
		t.Fatalf("%+v %v", got, err)
	}
}
