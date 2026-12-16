package main

import (
	"runtime"
	"testing"
)

func TestShouldReleaseHeap(t *testing.T) {
	cases := []struct {
		name string
		ms   runtime.MemStats
		want bool
	}{
		{"闲置未归还超阈值", runtime.MemStats{HeapIdle: 100 << 20, HeapReleased: 10 << 20, HeapInuse: 20 << 20}, true},
		{"未归还未超阈值", runtime.MemStats{HeapIdle: 40 << 20, HeapReleased: 30 << 20, HeapInuse: 10 << 20}, false},
		{"在用多于闲置仍触发（活制品保留期）", runtime.MemStats{HeapIdle: 100 << 20, HeapReleased: 0, HeapInuse: 200 << 20}, true},
		{"已归还不重复触发", runtime.MemStats{HeapIdle: 100 << 20, HeapReleased: 100 << 20, HeapInuse: 10 << 20}, false},
	}
	for _, c := range cases {
		if got := shouldReleaseHeap(&c.ms); got != c.want {
			t.Errorf("%s: shouldReleaseHeap=%v want %v", c.name, got, c.want)
		}
	}
}
