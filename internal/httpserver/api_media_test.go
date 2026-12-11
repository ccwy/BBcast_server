package httpserver

import (
	"testing"

	"bbcast/server/internal/media"
)

func TestMediaDownloadNameAddsExtension(t *testing.T) {
	cases := []struct {
		item media.Item
		want string
	}{
		{media.Item{ID: "a1", Name: "设备录音", Ext: "wav"}, "设备录音.wav"},
		{media.Item{ID: "a2", Name: "already.WAV", Ext: "wav"}, "already.WAV"},
		{media.Item{ID: "a3", Name: "", Ext: "wav"}, "a3.wav"},
	}
	for _, tc := range cases {
		if got := mediaDownloadName(tc.item); got != tc.want {
			t.Fatalf("mediaDownloadName(%+v) = %q, want %q", tc.item, got, tc.want)
		}
	}
}
