package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const defaultConfigPath = "/etc/kizuna/config.yaml"

// runServe 运行边车直到收到 SIGINT 或 SIGTERM。
func runServe(args []string, _ io.Writer, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", defaultConfigPath, "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return usageCode(err)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "加载配置失败: %v\n", err)
		return 1
	}
	log := newLogger(cfg.Log, stderr)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a, err := app.New(ctx, cfg, log)
	if err != nil {
		log.Error("startup failed", "error", err)
		return 1
	}
	if err := a.Run(ctx, nil, nil); err != nil {
		log.Error("sidecar stopped with error", "error", err)
		return 1
	}
	return 0
}

func newLogger(cfg config.Log, w io.Writer) *slog.Logger {
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.Level))
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Format == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

// runKeys 管理签名密钥集：init、prepare、activate、retire、list。
func runKeys(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "用法: kizuna keys <init|prepare|activate|retire|list> [--file 路径 | --config 路径] [kid]")
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("keys "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", "密钥集文件路径（缺省读取配置中的 keys.file）")
	cfgPath := fs.String("config", defaultConfigPath, "配置文件路径，用于定位 keys.file")
	validFor := fs.Duration("valid-for", 0, "新密钥的有效期；0 表示不过期")
	if err := fs.Parse(args[1:]); err != nil {
		return usageCode(err)
	}
	path := *file
	if path == "" {
		raw, err := os.ReadFile(*cfgPath) //nolint:gosec // 配置路径由运维在命令行指定。
		if err != nil {
			fmt.Fprintf(stderr, "需要 --file，或可读的 --config: %v\n", err)
			return 2
		}
		cfg, err := config.Parse(raw)
		if err != nil {
			fmt.Fprintf(stderr, "解析配置失败: %v\n", err)
			return 1
		}
		path = cfg.Keys.File
	}

	now := time.Now()
	var err error
	switch sub {
	case "init":
		var k keys.Key
		if k, err = keys.Init(path, now, *validFor); err == nil {
			fmt.Fprintf(stdout, "已创建密钥集 %s，active 密钥: %s\n", path, k.KID)
		}
	case "prepare":
		var k keys.Key
		if k, err = keys.Prepare(path, now, *validFor); err == nil {
			fmt.Fprintf(stdout, "已预发布 verify_only 密钥: %s\n至少等待一个缓存周期（1 小时）后再执行: kizuna keys activate %s\n", k.KID, k.KID)
		}
	case "activate", "retire":
		if fs.NArg() != 1 {
			fmt.Fprintf(stderr, "用法: kizuna keys %s <kid>\n", sub)
			return 2
		}
		kid := fs.Arg(0)
		if sub == "activate" {
			if err = keys.Activate(path, kid); err == nil {
				fmt.Fprintf(stdout, "已切换签名密钥为 %s；旧密钥保留为 verify_only，重叠期后执行 kizuna keys retire <旧 kid>\n", kid)
			}
		} else if err = keys.Retire(path, kid); err == nil {
			fmt.Fprintf(stdout, "已移除密钥 %s\n", kid)
		}
	case "list":
		var s keys.Set
		if s, err = keys.Load(path); err == nil {
			for _, k := range s.Keys {
				expires := "never"
				if !k.ExpiresAt.IsZero() {
					expires = k.ExpiresAt.Format(time.RFC3339)
				}
				fmt.Fprintf(stdout, "%-32s %-12s not_before=%s expires_at=%s\n", k.KID, k.Status, k.NotBefore.Format(time.RFC3339), expires)
			}
		}
	default:
		fmt.Fprintf(stderr, "未知子命令 keys %s\n", sub)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "keys %s 失败: %v\n", sub, err)
		return 1
	}
	return 0
}

// runControl 调用运行中边车的本地管理接口。
func runControl(cmd string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", defaultConfigPath, "配置文件路径（读取 server.local_listen 与共享密钥）")
	room := fs.String("room", "", "room federate/unfederate/transfer/transfer-cancel/continue/tombstone：本地房间 ID；room join/knock：联邦房间 ID；grants approve/reject/set：联邦房间 ID，留空表示本站全部房间")
	actor := fs.String("actor", "", "room federate/unfederate/transfer/continue/tombstone/join/knock：发起操作的本地用户 ID")
	domain := fs.String("domain", "", "peers add/remove/request/approve/reject：对端联邦域名；room join/knock：持有方域名（可选）；room directory：要查询的对端域名；room tombstone：续建房间的持有方域名（可选）")
	endpoint := fs.String("endpoint", "", "peers add/request：对端边车 origin URL（request 默认 https://<域名>）")
	insecure := fs.Bool("allow-insecure-http", false, "peers add/request：允许该对端明文 HTTP（仅联调）")
	kind := fs.String("kind", "", "blocks add/remove：屏蔽类型（user 或 server）")
	target := fs.String("target", "", "blocks add/remove：目标用户地址或服务器域名；room transfer：接任群主的远端用户地址")
	successor := fs.String("successor", "", "room tombstone：续建房间的联邦房间 ID")
	bot := fs.String("bot", "", "grants approve/reject/set：机器人的联邦地址（name@domain）")
	functions := fs.String("functions", "", "grants approve/set：允许的功能，逗号分隔；approve 留空表示按申请的全部同意，set 留空表示全部收回")
	duration := fs.String("duration", "", "grants approve/set：新增功能的期限（always、30d 或 7d），留空表示一直有效")
	reason := fs.String("reason", "", "blocks add：屏蔽原因说明；room knock：申请理由；room tombstone：归档说明")
	id := fs.Int64("id", 0, "dead-letters replay/delete：死信 ID")
	message := fs.String("message", "", "peers request：给对端运维的留言")
	limit := fs.Int("limit", 50, "dead-letters list：返回条数上限")
	user := fs.String("user", "", "profiles refresh：指定刷新单个远端用户（name@domain），留空刷新全部")
	if err := fs.Parse(args); err != nil {
		return usageCode(err)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "加载配置失败: %v\n", err)
		return 1
	}

	var method, path string
	var body any
	switch cmd {
	case "room list":
		method, path = http.MethodGet, app.PathRooms
	case "room federate":
		if *room == "" || *actor == "" {
			fmt.Fprintln(stderr, "用法: kizuna room federate --room <本地房间 ID> --actor <本地用户 ID>")
			return 2
		}
		method, path, body = http.MethodPost, "/local/v1/rooms/"+url.PathEscape(*room)+"/federate", app.FederateRequest{ActorLocalUserID: *actor}
	case "room unfederate":
		if *room == "" || *actor == "" {
			fmt.Fprintln(stderr, "用法: kizuna room unfederate --room <本地房间 ID> --actor <本地用户 ID>")
			return 2
		}
		method, path, body = http.MethodPost, "/local/v1/rooms/"+url.PathEscape(*room)+"/unfederate", app.FederateRequest{ActorLocalUserID: *actor}
	case "room join":
		if *room == "" || *actor == "" {
			fmt.Fprintln(stderr, "用法: kizuna room join --room <联邦房间 ID> --actor <本地用户 ID> [--domain <持有方域名>]")
			return 2
		}
		method, path, body = http.MethodPost, app.PathRoomJoin, app.JoinRoomRequest{ActorLocalUserID: *actor, FederationRoomID: *room, OwnerDomain: *domain}
	case "room knock":
		if *room == "" || *actor == "" {
			fmt.Fprintln(stderr, "用法: kizuna room knock --room <联邦房间 ID> --actor <本地用户 ID> [--domain <持有方域名>] [--reason <申请理由>]")
			return 2
		}
		method, path, body = http.MethodPost, app.PathRoomKnock, app.KnockRoomRequest{
			JoinRoomRequest: app.JoinRoomRequest{ActorLocalUserID: *actor, FederationRoomID: *room, OwnerDomain: *domain}, Reason: *reason,
		}
	case "room transfer":
		if *room == "" || *actor == "" || *target == "" {
			fmt.Fprintln(stderr, "用法: kizuna room transfer --room <本地房间 ID> --actor <本地用户 ID> --target <接任者联邦地址>")
			return 2
		}
		method, path = http.MethodPost, "/local/v1/rooms/"+url.PathEscape(*room)+"/transfer"
		body = app.TransferRoomRequest{ActorLocalUserID: *actor, TargetFederationID: *target}
	case "room continue":
		if *room == "" || *actor == "" {
			fmt.Fprintln(stderr, "用法: kizuna room continue --room <本地房间 ID> --actor <本地用户 ID>")
			return 2
		}
		method, path = http.MethodPost, "/local/v1/rooms/"+url.PathEscape(*room)+"/continue"
		body = app.ContinueRoomRequest{ActorLocalUserID: *actor}
	case "room tombstone":
		if *room == "" || *actor == "" || *successor == "" {
			fmt.Fprintln(stderr, "用法: kizuna room tombstone --room <本地房间 ID> --actor <本地用户 ID> --successor <续建房间的联邦房间 ID> [--domain <续建房间的持有方域名>] [--reason <说明>]")
			return 2
		}
		method, path = http.MethodPost, "/local/v1/rooms/"+url.PathEscape(*room)+"/tombstone"
		body = app.TombstoneRoomRequest{ActorLocalUserID: *actor, RoomTombstonePayload: adapterv1.RoomTombstonePayload{
			SuccessorFederationRoomID: *successor, SuccessorOwnerDomain: *domain, Reason: *reason,
		}}
	case "room transfer-cancel":
		if *room == "" {
			fmt.Fprintln(stderr, "用法: kizuna room transfer-cancel --room <本地房间 ID>")
			return 2
		}
		method, path = http.MethodDelete, "/local/v1/rooms/"+url.PathEscape(*room)+"/transfer"
	case "room transfers":
		method, path = http.MethodGet, app.PathTransfers
	case "room directory":
		if *domain == "" {
			fmt.Fprintln(stderr, "用法: kizuna room directory --domain <对端联邦域名>")
			return 2
		}
		method, path = http.MethodGet, app.PathDirectory+"?limit="+strconv.Itoa(protocol.MaxDirectoryLimit)+"&peer="+url.QueryEscape(*domain)
	case "peers list":
		method, path = http.MethodGet, app.PathPeers
	case "peers add":
		if *domain == "" || *endpoint == "" {
			fmt.Fprintln(stderr, "用法: kizuna peers add --domain <域名> --endpoint <origin> [--allow-insecure-http]")
			return 2
		}
		method, path, body = http.MethodPost, app.PathPeers, app.AddPeerRequest{Domain: *domain, Endpoint: *endpoint, AllowInsecureHTTP: *insecure}
	case "peers remove":
		if *domain == "" {
			fmt.Fprintln(stderr, "用法: kizuna peers remove --domain <域名>")
			return 2
		}
		method, path = http.MethodDelete, app.PathPeers+"/"+url.PathEscape(*domain)
	case "peers request":
		if *domain == "" {
			fmt.Fprintln(stderr, "用法: kizuna peers request --domain <对端域名> [--endpoint <origin>] [--message <留言>]")
			return 2
		}
		method, path, body = http.MethodPost, app.PathPeerRequest, app.RequestPeeringRequest{
			Domain: *domain, Endpoint: *endpoint, Message: *message, AllowInsecureHTTP: *insecure,
		}
	case "peers requests":
		method, path = http.MethodGet, app.PathPeerRequests
	case "peers approve", "peers reject":
		decision := strings.TrimPrefix(cmd, "peers ")
		if *domain == "" {
			fmt.Fprintf(stderr, "用法: kizuna peers %s --domain <申请方域名>\n", decision)
			return 2
		}
		method, path = http.MethodPost, app.PathPeerRequests+"/"+url.PathEscape(*domain)+"/"+decision
	case "grants list":
		method, path = http.MethodGet, app.PathBotGrants
	case "grants link":
		method, path = http.MethodPost, app.PathBotGrantsLink
	case "grants approve", "grants reject", "grants set":
		if *bot == "" {
			fmt.Fprintf(stderr, "用法: kizuna %s --bot <机器人联邦地址> [--room <联邦房间 ID>] [--functions <功能,功能>] [--duration <always|30d|7d>]\n", cmd)
			return 2
		}
		names := []string{}
		if *functions != "" {
			names = strings.Split(*functions, ",")
		}
		if cmd == "grants set" {
			method, path, body = http.MethodPut, app.PathBotGrants, app.BotGrantRequest{Bot: *bot, Room: *room, Functions: names, Duration: *duration}
			break
		}
		decision := app.BotGrantDecision{Bot: *bot, Room: *room, Action: strings.TrimPrefix(cmd, "grants "), Values: map[string]json.RawMessage{}}
		if cmd == "grants approve" {
			if len(names) > 0 {
				raw, _ := json.Marshal(names) // 字符串切片不会编码失败。
				decision.Values[adapterv1.CardValueFunctions] = raw
			}
			if *duration != "" {
				raw, _ := json.Marshal(*duration)
				decision.Values[adapterv1.CardValueDuration] = raw
			}
		}
		method, path, body = http.MethodPost, app.PathBotGrantDecide, decision
	case "blocks list":
		method, path = http.MethodGet, app.PathBlocks
	case "blocks add":
		if (*kind != "user" && *kind != "server") || *target == "" {
			fmt.Fprintln(stderr, "用法: kizuna blocks add --kind <user|server> --target <目标> [--reason <原因>]")
			return 2
		}
		method, path, body = http.MethodPost, app.PathBlocks, app.BlockRequest{Kind: store.BlockKind(*kind), Target: *target, Reason: *reason}
	case "blocks remove":
		if (*kind != "user" && *kind != "server") || *target == "" {
			fmt.Fprintln(stderr, "用法: kizuna blocks remove --kind <user|server> --target <目标>")
			return 2
		}
		method, path = http.MethodDelete, app.PathBlocks+"/"+url.PathEscape(*kind)+"/"+url.PathEscape(*target)
	case "dead-letters list":
		method, path = http.MethodGet, fmt.Sprintf("%s?limit=%d", app.PathDeadLetters, *limit)
	case "dead-letters replay":
		if *id <= 0 {
			fmt.Fprintln(stderr, "用法: kizuna dead-letters replay --id <死信 ID>")
			return 2
		}
		method, path = http.MethodPost, fmt.Sprintf("%s/%d/replay", app.PathDeadLetters, *id)
	case "dead-letters delete":
		if *id <= 0 {
			fmt.Fprintln(stderr, "用法: kizuna dead-letters delete --id <死信 ID>")
			return 2
		}
		method, path = http.MethodDelete, fmt.Sprintf("%s/%d", app.PathDeadLetters, *id)
	case "profiles refresh":
		method, path, body = http.MethodPost, app.PathProfilesRefresh, app.RefreshProfilesRequest{FederationID: *user}
	case "mappings rebuild":
		method, path = http.MethodPost, app.PathRebuild
	case "snapshot":
		method, path = http.MethodPost, app.PathSnapshot
	case "status":
		method, path = http.MethodGet, app.PathStatus
	}
	raw, status, err := callLocal(cfg, method, path, body)
	if err != nil {
		fmt.Fprintf(stderr, "调用边车本地接口失败: %v\n", err)
		return 1
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, raw, "", "  ") == nil {
		raw = pretty.Bytes()
	}
	if status < 200 || status > 299 {
		fmt.Fprintf(stderr, "边车返回 %d:\n%s\n", status, raw)
		return 1
	}
	fmt.Fprintf(stdout, "%s\n", raw)
	return 0
}

func callLocal(cfg *config.Config, method, path string, body any) ([]byte, int, error) {
	host, port, err := net.SplitHostPort(cfg.Server.LocalListen)
	if err != nil {
		return nil, 0, err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(encoded)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// 目标是运维配置的本机边车本地监听地址，不是外部输入。
	req, err := http.NewRequestWithContext(ctx, method, "http://"+net.JoinHostPort(host, port)+path, reader) //nolint:gosec // 见上。
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+cfg.Site.Secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // 同上：请求本机边车的本地接口。
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return raw, resp.StatusCode, err
}

func usageCode(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}
