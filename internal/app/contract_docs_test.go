package app_test

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"gopkg.in/yaml.v3"
)

// 本文件防止对外文档与代码漂移：接入方按文档实现，任何遗漏或字段不符都会造成站点间数据不一致。

const repoRoot = "../.."

func readDoc(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, path))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// constants 返回源文件中名字匹配前缀的字符串常量值。
func constants(t *testing.T, path, prefix string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(repoRoot, path), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if !strings.HasPrefix(name.Name, prefix) || i >= len(spec.Values) {
				continue
			}
			if lit, ok := spec.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				v, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, v)
			}
		}
		return true
	})
	if len(out) == 0 {
		t.Fatalf("no %s* constants in %s", prefix, path)
	}
	return out
}

// routes 返回源文件里 HandleFunc 注册的「方法 路径」；pathOf 把第一个参数表达式还原为路径。
func routes(t *testing.T, path string, names map[string]string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(repoRoot, path), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var eval func(e ast.Expr) string
	eval = func(e ast.Expr) string {
		switch e := e.(type) {
		case *ast.BasicLit:
			v, _ := strconv.Unquote(e.Value)
			return v
		case *ast.BinaryExpr:
			return eval(e.X) + eval(e.Y)
		case *ast.Ident:
			return names[e.Name]
		case *ast.SelectorExpr:
			return names[e.Sel.Name]
		}
		return ""
	}
	var out []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "HandleFunc" {
			return true
		}
		if route := eval(call.Args[0]); strings.Contains(route, " /") {
			out = append(out, route)
		}
		return true
	})
	if len(out) == 0 {
		t.Fatalf("no routes in %s", path)
	}
	return out
}

func namedConstants(t *testing.T, path, prefix string) map[string]string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(repoRoot, path), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	ast.Inspect(file, func(n ast.Node) bool {
		if spec, ok := n.(*ast.ValueSpec); ok {
			for i, name := range spec.Names {
				if strings.HasPrefix(name.Name, prefix) && i < len(spec.Values) {
					if lit, ok := spec.Values[i].(*ast.BasicLit); ok {
						out[name.Name], _ = strconv.Unquote(lit.Value)
					}
				}
			}
		}
		return true
	})
	return out
}

// mentions 断言文档以反引号或代码块提到每个标识。
func mentions(t *testing.T, doc string, ids []string) {
	t.Helper()
	text := readDoc(t, doc)
	for _, id := range ids {
		// 标识后不得紧跟同类字符，避免 core.media 被 core.media.file 误判为已提及。
		if !regexp.MustCompile(`(^|[^A-Za-z0-9_.])` + regexp.QuoteMeta(id) + `($|[^A-Za-z0-9_.]|\.($|[^a-z*]))`).MatchString(text) {
			t.Errorf("%s does not mention %s", doc, id)
		}
	}
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// mentionsRoutes 断言文档提到每个「方法 路径」；路径参数名不参与比较。
func mentionsRoutes(t *testing.T, doc string, want []string) {
	t.Helper()
	text := pathParam.ReplaceAllString(readDoc(t, doc), "{}")
	for _, r := range want {
		method, path, _ := strings.Cut(r, " ")
		path = pathParam.ReplaceAllString(path, "{}")
		pattern := `(^|[^A-Z])` + method + "(/HEAD|/DELETE|`/`HEAD)?`?\\s+`?" + regexp.QuoteMeta(path) + `($|[^A-Za-z0-9_/{-])`
		if !regexp.MustCompile(`(?m)` + pattern).MatchString(text) {
			t.Errorf("%s does not document %s", doc, r)
		}
	}
}

func openAPIRoutes(t *testing.T) []string {
	t.Helper()
	var doc struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal([]byte(readDoc(t, "api/adapter/v1/openapi.yaml")), &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	for path, methods := range doc.Paths {
		for m := range methods {
			if slices.Contains([]string{"get", "put", "post", "patch", "delete"}, m) {
				out = append(out, strings.ToUpper(m)+" "+path)
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestDocsCoverCapabilitiesEventsAndEndpoints(t *testing.T) {
	const constantsFile, llms = "adapter/v1/constants.go", "llms.txt"
	const skill, spec = "skills/kizuna-adapter-integration/SKILL.md", "docs/protocol/v1.md"
	const openapi, guide = "api/adapter/v1/openapi.yaml", "docs/guides/deployment.md"

	caps := constants(t, constantsFile, "Capability")
	for _, doc := range []string{llms, skill, spec, openapi} {
		mentions(t, doc, caps)
	}
	mentions(t, spec, constants(t, "internal/protocol/protocol.go", "Capability"))
	for _, c := range caps {
		// ext.bot.functions 只用于站点与边车之间，不在服务器间声明。
		if c != adapterv1.CapabilityExtBotFunctions && !slices.Contains(protocol.Implemented, c) {
			t.Errorf("capability %s is not implemented by the sidecar", c)
		}
	}

	// 简写形式「`a.create` / `vote` / `close`」展开后再比较。
	events := constants(t, constantsFile, "Event")
	grouped := []string{adapterv1.EventExtPollVote, adapterv1.EventExtPollClose}
	for _, doc := range []string{llms, spec} {
		mentions(t, doc, slices.DeleteFunc(slices.Clone(events), func(e string) bool { return slices.Contains(grouped, e) }))
	}
	codes := slices.DeleteFunc(constants(t, "internal/protocol/errors.go", "Code"), func(c string) bool { return c == protocol.CodeNetwork })
	mentions(t, spec, codes) // NETWORK_ERROR 只在本机使用，不上线路。
	mentions(t, openapi, constants(t, constantsFile, "ErrorCode"))

	mentionsRoutes(t, llms, openAPIRoutes(t))
	mentionsRoutes(t, spec, routes(t, "internal/s2s/server.go", map[string]string{"WellKnownPath": protocol.WellKnownPath, "PathPrefix": protocol.PathPrefix}))

	names := namedConstants(t, "internal/app/local.go", "Path")
	local := routes(t, "internal/app/local.go", names)
	text := readDoc(t, guide) + readDoc(t, llms)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if name == "PathPublicMedia" {
			continue
		}
		parts := pathParam.Split(names[name], -1)
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		if !regexp.MustCompile(strings.Join(parts, `[{<][^}>]+[}>]`)).MatchString(text) {
			t.Errorf("local endpoint %s is not documented", names[name])
		}
	}
	siteFacing := []string{
		"PathPush", "PathFederate", "PathUnfederate", "PathRoomTransfer", "PathRoomContinue", "PathRoomTombstone",
		"PathRoomJoin", "PathRoomKnock", "PathDirectory", "PathDMOpen", "PathEphemeral", "PathProfilesRefresh",
	}
	var site []string
	for _, r := range local {
		_, path, _ := strings.Cut(r, " ")
		if slices.ContainsFunc(siteFacing, func(n string) bool { return names[n] == path }) {
			site = append(site, r)
		}
	}
	mentionsRoutes(t, llms, site)
}

// TestDocsMatchConformanceSuite 验证文档中的用例数与分组列表和套件一致。
func TestDocsMatchConformanceSuite(t *testing.T) {
	cases := conformance.DefaultCases()
	groups := conformance.Groups(cases)
	count := regexp.MustCompile(`(\d+)\s*(?:项|条)(?:一致性)?用例`)
	for _, doc := range []string{"llms.txt", "skills/kizuna-adapter-integration/SKILL.md", "README.md"} {
		found := count.FindAllStringSubmatch(readDoc(t, doc), -1)
		if len(found) == 0 {
			t.Errorf("%s does not state the number of cases", doc)
		}
		for _, m := range found {
			if m[1] != strconv.Itoa(len(cases)) {
				t.Errorf("%s says %q, the suite has %d", doc, m[0], len(cases))
			}
		}
	}
	text := readDoc(t, "llms.txt")
	if !strings.Contains(text, fmt.Sprintf("%d 个分组", len(groups))) {
		t.Errorf("llms.txt must say %d 个分组", len(groups))
	}
	_, list, ok := strings.Cut(text, "可用分组：")
	if !ok {
		t.Fatal("llms.txt has no group list")
	}
	var documented []string
	for _, m := range regexp.MustCompile("`([a-z0-9-]+)`").FindAllStringSubmatch(strings.SplitN(list, "\n", 2)[0], -1) {
		documented = append(documented, m[1])
	}
	slices.Sort(documented)
	if !slices.Equal(documented, groups) {
		t.Errorf("group list in llms.txt = %v, want %v", documented, groups)
	}
}

// eventContents 是各持久化事件在线路上的 content 结构。
var eventContents = map[string]any{
	adapterv1.EventMessageText:      adapterv1.TextMessageContent{},
	adapterv1.EventMessageMedia:     adapterv1.MediaMessageContent{},
	adapterv1.EventMessageEdit:      adapterv1.MessageEditPayload{},
	adapterv1.EventMessageRedact:    adapterv1.MessageRedactPayload{},
	adapterv1.EventRoomInvite:       protocol.InviteContent{},
	adapterv1.EventRoomInviteRevoke: adapterv1.RoomInviteRevokePayload{},
	adapterv1.EventRoomUpdate:       adapterv1.RoomUpdatePayload{},
	adapterv1.EventRoomAccess:       adapterv1.RoomAccessPayload{},
	adapterv1.EventRoomPins:         adapterv1.RoomPins{},
	adapterv1.EventRoomUnfederated:  protocol.UnfederateContent{},
	adapterv1.EventRoomTransfer:     protocol.TransferContent{},
	adapterv1.EventRoomTombstone:    protocol.TombstoneContent{},
	adapterv1.EventMemberJoin:       protocol.MemberContent{},
	adapterv1.EventMemberLeave:      protocol.MemberContent{},
	adapterv1.EventMemberKick:       adapterv1.GovernanceMemberPayload{},
	adapterv1.EventMemberMute:       adapterv1.GovernanceMemberPayload{},
	adapterv1.EventMemberRole:       adapterv1.GovernanceMemberPayload{},
	adapterv1.EventReadAdvance:      adapterv1.ReadAdvancePayload{},
	adapterv1.EventUserProfile:      adapterv1.UserProfilePayload{},
	adapterv1.EventUserDeleted:      adapterv1.UserDeletedPayload{},
	adapterv1.EventExtReactionSet:   adapterv1.ReactionSetPayload{},
	adapterv1.EventExtSticker:       adapterv1.StickerContent{},
	adapterv1.EventExtPat:           adapterv1.PatContent{},
	adapterv1.EventExtPollCreate:    adapterv1.PollCreateContent{},
	adapterv1.EventExtPollVote:      adapterv1.PollVoteContent{},
	adapterv1.EventExtPollClose:     adapterv1.PollCloseContent{},
	adapterv1.EventExtCardCreate:    adapterv1.CardContent{},
	adapterv1.EventExtCardAnswer:    adapterv1.CardAnswerContent{},
	adapterv1.EventExtCardClose:     adapterv1.CardCloseContent{},
}

type jsonField struct {
	typ      reflect.Type
	optional bool
}

// jsonFields 返回结构体的 JSON 字段（含匿名嵌入）。
func jsonFields(typ reflect.Type) map[string]jsonField {
	out := map[string]jsonField{}
	for i := range typ.NumField() {
		f := typ.Field(i)
		tag := f.Tag.Get("json")
		if f.Anonymous && tag == "" {
			maps.Copy(out, jsonFields(f.Type))
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if name != "" && name != "-" {
			out[name] = jsonField{typ: f.Type, optional: strings.Contains(opts, "omitempty")}
		}
	}
	return out
}

// matchExample 断言示例只含结构体的字段、且不遗漏必填字段；嵌套对象递归检查。
func matchExample(t *testing.T, where string, example any, typ reflect.Type) {
	t.Helper()
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch v := example.(type) {
	case []any:
		if typ.Kind() != reflect.Slice || typ == reflect.TypeFor[json.RawMessage]() {
			t.Errorf("%s is an array in the documentation, %s in code", where, typ)
			return
		}
		for i, item := range v {
			if item != nil {
				matchExample(t, fmt.Sprintf("%s[%d]", where, i), item, typ.Elem())
			}
		}
	case map[string]any:
		if typ.Kind() != reflect.Struct {
			return
		}
		if _, abbreviated := v["…"]; abbreviated {
			return // 示例写作 {…}，结构见别处。
		}
		fields := jsonFields(typ)
		for name, value := range v {
			f, ok := fields[name]
			if !ok {
				t.Errorf("%s documents unknown field %q (%s has %v)", where, name, typ, slices.Sorted(maps.Keys(fields)))
				continue
			}
			matchExample(t, where+"."+name, value, f.typ)
		}
		for name, f := range fields {
			if _, ok := v[name]; !ok && !f.optional {
				t.Errorf("%s omits required field %q", where, name)
			}
		}
	}
}

// TestProtocolContentExamplesMatchTypes 验证协议文档中每种事件的 content 示例与实际收发的结构一致。
func TestProtocolContentExamplesMatchTypes(t *testing.T) {
	seen := map[string]bool{}
	row := regexp.MustCompile("(?m)^\\| `(kizuna\\.[a-z._]+)` \\| `(\\{.*?\\})` \\|(.*)$")
	for _, m := range row.FindAllStringSubmatch(readDoc(t, "docs/protocol/v1.md"), -1) {
		event := m[1]
		typ, ok := eventContents[event]
		if !ok {
			t.Errorf("no content type registered for %s", event)
			continue
		}
		seen[event] = true
		raw := strings.NewReplacer("{…}", `{"…":0}`, "{...}", `{"…":0}`, "[…]", "[]", "[...]", "[]").Replace(m[2])
		var example any
		if err := json.Unmarshal([]byte(raw), &example); err != nil {
			t.Errorf("%s example is not valid JSON: %v\n%s", event, err, raw)
			continue
		}
		matchExample(t, event, example, reflect.TypeOf(typ))
		// 可选字段不必出现在示例里，但必须在该行提到，否则接入方不知道它存在。
		for name, f := range jsonFields(reflect.TypeOf(typ)) {
			if f.optional && !strings.Contains(m[0], `"`+name+`"`) && !strings.Contains(m[3], "`"+name+"`") && !ignoredField[event+"."+name] {
				t.Errorf("%s does not document optional field %q", event, name)
			}
		}
	}
	for event := range eventContents {
		if !seen[event] {
			t.Errorf("docs/protocol/v1.md has no content example for %s", event)
		}
		if _, known := protocol.Lookup(event); !known {
			t.Errorf("%s is not a known protocol event", event)
		}
	}
}

// ignoredField 列出类型中存在、但该事件不会携带的字段。
var ignoredField = map[string]bool{
	adapterv1.EventMemberLeave + ".role":    true,
	adapterv1.EventMemberLeave + ".is_bot":  true,
	adapterv1.EventMemberLeave + ".room":    true,
	adapterv1.EventMemberLeave + ".members": true,

	adapterv1.EventMemberKick + ".role":        true,
	adapterv1.EventMemberKick + ".muted":       true,
	adapterv1.EventMemberKick + ".muted_until": true,
	adapterv1.EventMemberMute + ".role":        true,
	adapterv1.EventMemberRole + ".muted":       true,
	adapterv1.EventMemberRole + ".muted_until": true,
	adapterv1.EventMemberRole + ".reason":      true,
}

// TestProtocolBodyExamplesMatchTypes 验证协议文档中请求与响应示例的字段。
func TestProtocolBodyExamplesMatchTypes(t *testing.T) {
	text := readDoc(t, "docs/protocol/v1.md")
	types := map[string][]any{ // 小节标题前缀 → 依次出现的 JSON 示例的结构
		"### `GET /.well-known/kizuna`":                 {protocol.WellKnown{}},
		"## 4. 事件信封":                                    {protocol.Event{}},
		"### `POST /_kizuna/v1/rooms/{room}/submit` 响应": {protocol.SubmitResponse{}},
		"### `POST /_kizuna/v1/submit/batch`":           {protocol.SubmitBatchResponse{}},
		"### `POST /_kizuna/v1/events/deliver` 响应":      {protocol.DeliverResponse{}},
		"### 提交、补发与资料拉取的鉴权":                             {protocol.Profile{}},
		"### `POST /_kizuna/v1/ephemeral` 请求":           {protocol.EphemeralEvent{}, protocol.EphemeralEvent{}, protocol.EphemeralEvent{}},
		"### 入群申请":                                      {protocol.KnockRequest{}, protocol.KnockResponse{}, protocol.KnockResult{}},
		"### 归属移交":                                      {protocol.TransferRequest{}, protocol.TransferResponse{}},
		"### 房间目录":                                      {protocol.DirectoryResponse{}},
		"### 机器人命令":                                     {protocol.BotCommandsResponse{}},
		"### 机器人权限":                                     {protocol.GrantRequest{}, protocol.GrantReleaseRequest{}, protocol.GrantState{}, protocol.CallRequest{}, protocol.CallState{}},
		"### 对接申请":                                      {protocol.PeeringRequest{}, protocol.PeeringResponse{}},
		"### `POST /_kizuna/v1/dm/open` 请求与响应":          {protocol.DMOpenRequest{}, protocol.DMOpenResponse{}},
	}
	block := regexp.MustCompile("(?s)```json\n(.*?)\n```")
	for heading, want := range types {
		_, section, ok := strings.Cut(text, "\n"+heading)
		if !ok {
			t.Errorf("docs/protocol/v1.md has no section %q", heading)
			continue
		}
		if i := regexp.MustCompile(`\n##+ `).FindStringIndex(section); i != nil {
			section = section[:i[0]]
		}
		blocks := block.FindAllStringSubmatch(section, -1)
		if len(blocks) != len(want) {
			t.Errorf("%s has %d JSON examples, want %d", heading, len(blocks), len(want))
			continue
		}
		for i, b := range blocks {
			var example any
			if err := json.Unmarshal([]byte(b[1]), &example); err != nil {
				t.Errorf("%s example %d: %v", heading, i+1, err)
				continue
			}
			matchExample(t, heading, example, reflect.TypeOf(want[i]))
		}
	}
}
