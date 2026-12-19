package proc

import (
	"testing"
	"time"
)

func BenchmarkCollect(b *testing.B) {
	c := New("demo", 5*time.Second, nil)
	b.ReportAllocs()
	for b.Loop() {
		c.Collect()
	}
}

func BenchmarkSources(b *testing.B) {
	b.Run("CPU", func(b *testing.B) {
		for b.Loop() {
			readCPU()
		}
	})
	b.Run("Mem", func(b *testing.B) {
		for b.Loop() {
			memInfo()
		}
	})
	b.Run("Disks", func(b *testing.B) {
		for b.Loop() {
			readDiskIO()
		}
	})
	b.Run("Mounts", func(b *testing.B) {
		for b.Loop() {
			readMounts()
		}
	})
	b.Run("Temp", func(b *testing.B) {
		for b.Loop() {
			readTemp()
		}
	})
}
