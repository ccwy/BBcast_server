//go:build linux

package artifact

import (
	"os"

	"golang.org/x/sys/unix"
)

// dropPageCache 丢弃文件页缓存：制品落 tmp/设备下载读过的页留在
// 内核 page cache，docker/NAS 面板计入容器内存，表现为包已落盘
// 内存还涨一个包大小不回落。丢缓存不影响重试（再读走磁盘）。
func dropPageCache(f *os.File) {
	_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
}
