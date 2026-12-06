package apkmeta

import (
	"archive/zip"
)

// PackageName 尝试读取 APK 的包名。
// TODO(Phase2): 解析二进制 AndroidManifest.xml（AXML）提取 package / versionName；
// Phase1 允许返回空字符串，不阻断上传与安装流程。
func PackageName(path string) (pkg string, versionName string) {
	r, err := zip.OpenReader(path)
	if err != nil {
		return "", ""
	}
	defer r.Close()
	for _, f := range r.File {
		if f.Name == "AndroidManifest.xml" {
			// 二进制 XML，Phase1 不解析
			return "", ""
		}
	}
	return "", ""
}
