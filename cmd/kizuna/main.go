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

// run 返回进程退出码：0 成功，1 执行失败，2 用法错误。
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	switch args[0] {
	case "version", "--version":
		if len(args) != 1 {
			printUsage(stderr)
			return 2
		}
		fmt.Fprintln(stdout, buildinfo.Version())
		return 0
	case "conformance":
		return runConformance(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "用法: kizuna <version|conformance> [选项]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "子命令:")
	fmt.Fprintln(w, "  version       打印当前版本号")
	fmt.Fprintln(w, "  conformance   对站点适配接口运行黑盒一致性测试套件")
}
