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
	case "serve":
		return runServe(args[1:], stdout, stderr)
	case "keys":
		return runKeys(args[1:], stdout, stderr)
	case "status", "snapshot":
		return runControl(args[0], args[1:], stdout, stderr)
	case "room":
		if len(args) < 2 || (args[1] != "federate" && args[1] != "unfederate" && args[1] != "list") {
			printUsage(stderr)
			return 2
		}
		return runControl("room "+args[1], args[2:], stdout, stderr)
	case "mappings":
		if len(args) < 2 || args[1] != "rebuild" {
			printUsage(stderr)
			return 2
		}
		return runControl("mappings rebuild", args[2:], stdout, stderr)
	case "profiles":
		if len(args) < 2 || args[1] != "refresh" {
			printUsage(stderr)
			return 2
		}
		return runControl("profiles refresh", args[2:], stdout, stderr)
	case "peers":
		if len(args) < 2 || (args[1] != "list" && args[1] != "add" && args[1] != "remove") {
			printUsage(stderr)
			return 2
		}
		return runControl("peers "+args[1], args[2:], stdout, stderr)
	case "blocks":
		if len(args) < 2 || (args[1] != "list" && args[1] != "add" && args[1] != "remove") {
			printUsage(stderr)
			return 2
		}
		return runControl("blocks "+args[1], args[2:], stdout, stderr)
	case "dead-letters":
		if len(args) < 2 || (args[1] != "list" && args[1] != "replay" && args[1] != "delete") {
			printUsage(stderr)
			return 2
		}
		return runControl("dead-letters "+args[1], args[2:], stdout, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "用法: kizuna <子命令> [选项]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "子命令:")
	fmt.Fprintln(w, "  serve               运行边车（--config 配置文件）")
	fmt.Fprintln(w, "  keys                管理签名密钥：init、prepare、activate、retire、list")
	fmt.Fprintln(w, "  room                房间联邦管理：list、federate、unfederate")
	fmt.Fprintln(w, "  peers               对端白名单管理：list、add、remove")
	fmt.Fprintln(w, "  blocks              屏蔽列表管理：list、add、remove")
	fmt.Fprintln(w, "  dead-letters        死信管理：list、replay、delete")
	fmt.Fprintln(w, "  profiles refresh    立即重拉远端影子用户资料与头像链接（可选 --user）")
	fmt.Fprintln(w, "  mappings rebuild    从站点重建 ID 映射")
	fmt.Fprintln(w, "  snapshot            立即生成数据库快照")
	fmt.Fprintln(w, "  status              查看运行状态与最近的死信")
	fmt.Fprintln(w, "  conformance         对站点适配接口运行黑盒一致性测试套件")
	fmt.Fprintln(w, "  version             打印当前版本号")
}
