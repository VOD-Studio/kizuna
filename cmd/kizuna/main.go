// Command kizuna 是站点间聊天联邦边车。
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/VOD-Studio/kizuna/internal/buildinfo"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run 返回进程退出码：0 成功，2 用法错误。
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		fmt.Fprintln(stdout, buildinfo.Version())
		return 0
	}
	fmt.Fprintln(stderr, "用法: kizuna version")
	return 2
}
