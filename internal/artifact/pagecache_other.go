//go:build !linux

package artifact

import "os"

// dropPageCache 非 Linux 平台无 fadvise，空操作（服务端只发 Linux）。
func dropPageCache(f *os.File) {}
