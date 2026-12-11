// Package transcode 把设备/服务端录制的 WAV 转成浏览器更容易播放的 MP3。
package transcode

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// FFmpegPath 返回 ffmpeg 可执行文件路径，可用 FFMPEG_PATH 覆盖。
func FFmpegPath() string {
	if p := strings.TrimSpace(os.Getenv("FFMPEG_PATH")); p != "" {
		return p
	}
	return "ffmpeg"
}

// Available 报告当前环境是否能执行 ffmpeg。
func Available() bool {
	_, err := exec.LookPath(FFmpegPath())
	return err == nil
}

// ToMP3 把 src 转成单声道 44.1kHz 128kbps MP3，返回临时文件路径。
// 调用方负责删除返回的文件；转换失败时返回错误，原文件保留。
func ToMP3(src string) (string, error) {
	if _, err := os.Stat(src); err != nil {
		return "", err
	}
	dir := filepath.Dir(src)
	out, err := os.CreateTemp(dir, "rec-*.mp3")
	if err != nil {
		return "", err
	}
	dst := out.Name()
	_ = out.Close()
	cmd := exec.Command(FFmpegPath(),
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", src,
		"-vn", "-ac", "1", "-ar", "44100",
		"-codec:a", "libmp3lame", "-b:a", "128k",
		dst,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(dst)
		msg := strings.TrimSpace(string(output))
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("ffmpeg 转 MP3 失败: %s", msg)
	}
	if st, err := os.Stat(dst); err != nil || st.Size() == 0 {
		_ = os.Remove(dst)
		return "", errors.New("ffmpeg 输出空文件")
	}
	return dst, nil
}
