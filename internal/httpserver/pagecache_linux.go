//go:build linux

package httpserver

import (
	"os"

	"golang.org/x/sys/unix"
)

// dropFilePageCache 丢弃文件页缓存：客户端包下载流式落盘本身不占
// 堆内存，但写过的页留在内核 page cache，docker/NAS 面板把页缓存
// 计入容器内存，表现为下载后内存涨了约一个文件大小且不回落。
// 落盘保存后包只在推送安装时才读，提前丢缓存不影响功能。
func dropFilePageCache(f *os.File) {
	_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
}
