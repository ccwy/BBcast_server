//go:build !linux

package httpserver

import "os"

// dropFilePageCache 非 Linux 平台无 fadvise，空操作（服务端只发 Linux）。
func dropFilePageCache(f *os.File) {}
