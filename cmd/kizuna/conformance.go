package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/VOD-Studio/kizuna/conformance"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
)

func runConformance(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("conformance", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		targetURL     string
		secret        string
		roomID        string
		localUserID   string
		pendingTxnID  string
		loginProbeURL string
		siteDomain    string
		groupsCSV     string
		capsCSV       string
		format        string
		jsonOut       string
		timeout       time.Duration
		useRefSite    bool
		listOnly      bool
	)

	fs.StringVar(&targetURL, "target", "", "目标站点适配接口基址，例如 http://127.0.0.1:8080/adapter/v1")
	fs.StringVar(&secret, "secret", "", "共享鉴权密钥（缺省读取环境变量 KIZUNA_ADAPTER_SECRET）")
	fs.StringVar(&roomID, "room-id", "", "用于联邦开关、发件箱与查询用例的已有本地房间 ID")
	fs.StringVar(&localUserID, "local-user-id", "", "用于操作与查询的已有本地普通用户 ID（非影子用户）")
	fs.StringVar(&pendingTxnID, "pending-txn-id", "", "可选：用于验证回声确认的待确认消息 txn_id")
	fs.StringVar(&loginProbeURL, "login-probe-url", "", "可选：登录探测 URL（POST {\"user_id\":\"...\"}，普通用户应返回 200，影子用户应返回 401/403）")
	fs.StringVar(&siteDomain, "site-domain", "", "可选：待测站点的联邦域名，用于验证 <local_user_id>@<域名> 解析到本地用户")
	fs.StringVar(&groupsCSV, "groups", "", "逗号分隔的用例分组过滤（留空运行全部分组）")
	fs.StringVar(&capsCSV, "capabilities", "", "逗号分隔的能力开关列表（留空则自动调用目标 GET /capabilities）")
	fs.StringVar(&format, "format", "text", "标准输出报告格式：text 或 json")
	fs.StringVar(&jsonOut, "json-out", "", "可选：同时将机器可读 JSON 报告写入指定文件路径")
	fs.DurationVar(&timeout, "timeout", 10*time.Second, "单条 HTTP 请求超时时间")
	fs.BoolVar(&useRefSite, "refsite", false, "启动内置内存参考站点并对其执行验收")
	fs.BoolVar(&listOnly, "list", false, "仅列出全部可用用例、分组与能力依赖")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if listOnly {
		printCaseList(stdout, conformance.DefaultCases())
		return 0
	}

	if format != "text" && format != "json" {
		fmt.Fprintf(stderr, "无效的 --format 值 %q，仅支持 text 或 json\n", format)
		return 2
	}

	ctx := context.Background()
	var stopRefSite func()
	if useRefSite {
		if targetURL != "" {
			fmt.Fprintln(stderr, "--refsite 与 --target 不能同时指定")
			return 2
		}
		baseURL, activeSecret, shutdown, err := startEmbeddedRefSite(ctx, secret)
		if err != nil {
			fmt.Fprintf(stderr, "启动内存参考站点失败: %v\n", err)
			return 1
		}
		stopRefSite = shutdown
		defer stopRefSite()

		targetURL = baseURL
		secret = activeSecret
		if roomID == "" {
			roomID = refsite.DefaultRoomID
		}
		if localUserID == "" {
			localUserID = refsite.DefaultLocalUserID
		}
		if pendingTxnID == "" {
			pendingTxnID = refsite.DefaultPendingTxnID
		}
		if loginProbeURL == "" {
			loginProbeURL = baseURL + refsite.LoginProbePath
		}
		if siteDomain == "" {
			siteDomain = "refsite.example"
		}
	} else {
		if targetURL == "" {
			fmt.Fprintln(stderr, "必须指定 --target <url> 或使用 --refsite")
			return 2
		}
		if secret == "" {
			secret = os.Getenv("KIZUNA_ADAPTER_SECRET")
		}
		if secret == "" {
			fmt.Fprintln(stderr, "必须通过 --secret 或环境变量 KIZUNA_ADAPTER_SECRET 提供共享密钥")
			return 2
		}
	}

	var caps []string
	if strings.TrimSpace(capsCSV) != "" {
		caps = splitCSV(capsCSV)
	}

	cfg := conformance.Config{
		TargetURL:     targetURL,
		Secret:        secret,
		RoomID:        roomID,
		LocalUserID:   localUserID,
		PendingTxnID:  pendingTxnID,
		LoginProbeURL: loginProbeURL,
		SiteDomain:    siteDomain,
		Groups:        splitCSV(groupsCSV),
		Capabilities:  caps,
		Timeout:       timeout,
	}

	report, err := conformance.Run(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "运行一致性测试套件失败: %v\n", err)
		return 1
	}

	if jsonOut != "" {
		var buf bytes.Buffer
		if err := conformance.WriteJSON(&buf, report); err != nil {
			fmt.Fprintf(stderr, "序列化 JSON 报告失败: %v\n", err)
			return 1
		}
		cleanPath := filepath.Clean(jsonOut)
		if err := os.WriteFile(cleanPath, buf.Bytes(), 0o600); err != nil {
			fmt.Fprintf(stderr, "写入 JSON 报告文件失败: %v\n", err)
			return 1
		}
	}

	switch format {
	case "json":
		if err := conformance.WriteJSON(stdout, report); err != nil {
			fmt.Fprintf(stderr, "输出 JSON 报告失败: %v\n", err)
			return 1
		}
	default:
		if err := conformance.WriteText(stdout, report); err != nil {
			fmt.Fprintf(stderr, "输出文本报告失败: %v\n", err)
			return 1
		}
	}

	if !report.Passed() {
		return 1
	}
	return 0
}

func startEmbeddedRefSite(ctx context.Context, secret string) (string, string, func(), error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", nil, err
	}
	site := refsite.New(refsite.Options{Secret: secret})
	srv := &http.Server{
		Handler:           site.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	shutdown := func() {
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}
	return "http://" + ln.Addr().String(), site.Secret(), shutdown, nil
}

func printCaseList(w io.Writer, cases []conformance.Case) {
	fmt.Fprintf(w, "可用分组: %s\n\n", strings.Join(conformance.Groups(cases), ", "))
	for _, c := range cases {
		caps := "-"
		if len(c.Capabilities) > 0 {
			caps = strings.Join(c.Capabilities, ",")
		}
		fmt.Fprintf(w, "%-52s  group=%-18s  caps=%-22s  %s\n", c.ID, c.Group, caps, c.Description)
	}
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}
