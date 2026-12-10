// Package buildinfo 暴露构建时注入的版本信息。
package buildinfo

import "runtime/debug"

// version 由发布构建通过 -ldflags "-X" 注入（不带 v 前缀，如 0.1.0）。
// 本地 go build 时为空，此时回退到模块版本（go install ...@v0.1.0 会带上），再回退到 "dev"。
var version string

// Version 返回当前二进制的版本号。
func Version() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}
