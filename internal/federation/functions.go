package federation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// 边车自带的功能（ADR-0019）；名称在 v1 内只增不改。
const (
	fnKick   = adapterv1.BotFunctionMemberKick
	fnMute   = adapterv1.BotFunctionMemberMute
	fnInvite = adapterv1.BotFunctionMemberInvite
	fnRedact = adapterv1.BotFunctionMessageRedact
	fnPins   = adapterv1.BotFunctionRoomPins
	fnUpdate = adapterv1.BotFunctionRoomUpdate
)

const (
	// maxFunctionParameters 是一项功能的参数上限；maxEditableParameters 使确认卡片不超过 20 个元素。
	maxFunctionParameters = 50
	maxEditableParameters = 19
	// maxMuteMinutes 是按时长禁言的上限（一年）。
	maxMuteMinutes = 365 * 24 * 60
)

var (
	functionName = regexp.MustCompile(`^[a-z][a-z0-9_.]{1,63}$`)
	paramName    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	// reservedPrefixes 是留给边车自带功能的名称前缀。
	reservedPrefixes = []string{"member.", "message.", "room."}
)

// builtinFunctions 是会改动边车自己的成员与房间状态的功能，参数与对应事件的内容相同。
var builtinFunctions = func() []adapterv1.BotFunction {
	object := func(required []string, props map[string]adapterv1.ParameterSchema) *adapterv1.ParameterSchema {
		return &adapterv1.ParameterSchema{Type: "object", Properties: props, Required: required}
	}
	text := func(title string, limit int) adapterv1.ParameterSchema {
		return adapterv1.ParameterSchema{Type: "string", Title: title, MaxLength: limit}
	}
	editable := func(s adapterv1.ParameterSchema) adapterv1.ParameterSchema {
		s.Editable = true
		return s
	}
	user := adapterv1.ParameterSchema{Type: "string", Title: "对象", Format: adapterv1.ParameterFormatUser}
	message := adapterv1.ParameterSchema{Type: "string", Title: "消息", Format: adapterv1.ParameterFormatMessage}
	until := text("到什么时候", 64)
	until.Description = "RFC 3339 时间，省略表示一直；要从执行时开始计时请改用 minutes"
	minutes := adapterv1.ParameterSchema{
		Type: "integer", Title: "多少分钟", Description: "从执行时开始计时，不能与 muted_until 同时使用", Minimum: new(1.0), Maximum: new(float64(maxMuteMinutes)),
	}
	avatar := text("头像", 256)
	avatar.Description = "联邦媒体 ID，省略表示不改"
	name, topic := text("名称", 100), text("简介", 500)
	name.Description, topic.Description = "省略表示不改", "省略表示不改"
	fs := []adapterv1.BotFunction{
		{
			Name: fnKick, Category: "成员管理", Title: "请人离开", Description: "把人请出聊天室，之后还能再进来",
			Parameters: object([]string{"target"}, map[string]adapterv1.ParameterSchema{"target": user, "reason": text("原因", 512)}),
			Risk:       adapterv1.FunctionRiskDanger, Scope: adapterv1.FunctionScopeRoom, Ask: adapterv1.FunctionAskRoomAdmin,
		},
		{
			Name: fnMute, Category: "成员管理", Title: "禁言", Description: "让人暂时不能说话，也可以解除",
			Parameters: object([]string{"target", "muted"}, map[string]adapterv1.ParameterSchema{
				"target": user, "muted": {Type: "boolean", Title: "禁言", Description: "false 表示解除"}, "muted_until": until, "minutes": minutes, "reason": text("原因", 512),
			}),
			Risk: adapterv1.FunctionRiskConfirm, Scope: adapterv1.FunctionScopeRoom, Ask: adapterv1.FunctionAskRoomAdmin,
		},
		{
			Name: fnInvite, Category: "成员管理", Title: "邀请成员", Description: "邀请成员加入或重新加入聊天室",
			Parameters: object([]string{"target"}, map[string]adapterv1.ParameterSchema{"target": user, "reason": text("原因", 512)}),
			Risk:       adapterv1.FunctionRiskConfirm, Scope: adapterv1.FunctionScopeRoom, Ask: adapterv1.FunctionAskRoomAdmin,
		},
		{
			Name: fnRedact, Category: "消息管理", Title: "撤回消息", Description: "撤回聊天室里的消息",
			Parameters: object([]string{"target"}, map[string]adapterv1.ParameterSchema{"target": message, "reason": text("原因", 512)}),
			Risk:       adapterv1.FunctionRiskConfirm, Scope: adapterv1.FunctionScopeRoom, Ask: adapterv1.FunctionAskRoomAdmin,
		},
		{
			Name: fnPins, Category: "消息管理", Title: "置顶消息", Description: "更换置顶的消息",
			Parameters: object([]string{"message_ids"}, map[string]adapterv1.ParameterSchema{
				"message_ids": {Type: "array", Title: "消息", Description: "更换后的完整列表，空数组表示全部取消", MaxItems: adapterv1.MaxPinnedMessages, Items: &message},
			}),
			Risk: adapterv1.FunctionRiskWrite, Scope: adapterv1.FunctionScopeRoom, Ask: adapterv1.FunctionAskRoomAdmin,
		},
		{
			Name: fnUpdate, Category: "聊天室资料", Title: "改聊天室资料", Description: "改名称、简介与头像",
			Parameters: object([]string{}, map[string]adapterv1.ParameterSchema{"name": editable(name), "topic": editable(topic), "avatar_media_id": avatar}),
			Risk:       adapterv1.FunctionRiskConfirm, Scope: adapterv1.FunctionScopeRoom, Ask: adapterv1.FunctionAskRoomAdmin,
		},
	}
	for i := range fs {
		fs[i].Revision = functionRevision(fs[i])
	}
	return fs
}()

func isBuiltin(name string) bool {
	return slices.ContainsFunc(builtinFunctions, func(f adapterv1.BotFunction) bool { return f.Name == name })
}

// functionRevision 由决定用户同意了什么的字段计算版本；两项策略均未开放时沿用旧版本散列。
func functionRevision(f adapterv1.BotFunction) string {
	sum := sha256.Sum256(mustJSON(adapterv1.BotFunction{
		Parameters: f.Parameters, Risk: f.Risk, Scope: f.Scope, Ask: f.Ask,
		Approval: f.Approval, Delegation: f.Delegation, Automation: f.Automation,
	}))
	return hex.EncodeToString(sum[:6])
}

// functions 返回站点此刻显式开放的功能：内置在前，自定义在后。
func (e *Engine) functions(ctx context.Context) ([]adapterv1.BotFunction, error) {
	if !e.siteDeclares(adapterv1.CapabilityExtBotFunctions) || !e.siteDeclares(adapterv1.CapabilityExtCard) {
		return []adapterv1.BotFunction{}, nil
	}
	list, err := e.site.ListBotFunctions(ctx)
	if err != nil {
		return nil, protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "site functions are unavailable")
	}
	items := list.Items[:min(len(list.Items), adapterv1.MaxBotFunctions)]
	out := make([]adapterv1.BotFunction, 0, min(len(builtinFunctions), len(list.Builtins))+len(items))
	for _, f := range builtinFunctions {
		if !slices.Contains(list.Builtins, f.Name) {
			continue
		}
		f.Approval = slices.Contains(list.Approval, f.Name)
		f.Delegation = slices.Contains(list.Delegation, f.Name)
		f.Automation = (f.Name == fnMute || f.Name == fnInvite) && slices.Contains(list.Automation, f.Name)
		if f.Approval || f.Delegation || f.Automation {
			f.Revision = functionRevision(f)
		}
		out = append(out, f)
	}
	for _, f := range items {
		if err := validateFunction(f); err != nil {
			e.log.Warn("site function ignored", "function", f.Name, "error", err)
			continue
		}
		if _, exists := findFunction(out, f.Name); exists {
			e.log.Warn("duplicate site function ignored", "function", f.Name)
			continue
		}
		f.Title = singleLine(f.Title, adapterv1.MaxBotFunctionTitleBytes)
		f.Description = singleLine(f.Description, adapterv1.MaxBotFunctionDescriptionBytes)
		f.Category = singleLine(f.Category, adapterv1.MaxBotFunctionCategoryBytes)
		f.Approval, f.Delegation, f.Automation = false, false, false
		f.Revision = functionRevision(f)
		out = append(out, f)
	}
	return out, nil
}

func findFunction(functions []adapterv1.BotFunction, name string) (adapterv1.BotFunction, bool) {
	i := slices.IndexFunc(functions, func(f adapterv1.BotFunction) bool { return f.Name == name })
	if i < 0 {
		return adapterv1.BotFunction{}, false
	}
	return functions[i], true
}

// validateFunction 校验站点登记的一项功能。
func validateFunction(f adapterv1.BotFunction) error {
	switch {
	case !functionName.MatchString(f.Name):
		return fmt.Errorf("invalid name %q", f.Name)
	case slices.ContainsFunc(reservedPrefixes, func(p string) bool { return strings.HasPrefix(f.Name, p) }):
		return fmt.Errorf("name %q is reserved for the sidecar", f.Name)
	case strings.TrimSpace(f.Title) == "" || len(f.Title) > adapterv1.MaxBotFunctionTitleBytes || len(f.Description) > adapterv1.MaxBotFunctionDescriptionBytes:
		return fmt.Errorf("%s: title is required and title or description is too long", f.Name)
	case len(f.Category) > adapterv1.MaxBotFunctionCategoryBytes:
		return fmt.Errorf("%s: category is too long", f.Name)
	case f.Risk != adapterv1.FunctionRiskConfirm && f.Risk != adapterv1.FunctionRiskDanger:
		return fmt.Errorf("%s: risk must be confirm or danger", f.Name)
	case f.Scope != adapterv1.FunctionScopeRoom && f.Scope != adapterv1.FunctionScopeSite:
		return fmt.Errorf("%s: invalid scope %q", f.Name, f.Scope)
	case f.Ask != adapterv1.FunctionAskLocalAdmin && f.Ask != adapterv1.FunctionAskLocalUser:
		return fmt.Errorf("%s: ask must be local_admin or local_user", f.Name)
	}
	if f.Parameters == nil {
		return nil
	}
	p := *f.Parameters
	if p.Type != "object" || len(p.Properties) > maxFunctionParameters {
		return fmt.Errorf("%s: parameters must be an object with at most %d properties", f.Name, maxFunctionParameters)
	}
	editable := 0
	for name, s := range p.Properties {
		if !paramName.MatchString(name) {
			return fmt.Errorf("%s: invalid parameter name %q", f.Name, name)
		}
		if err := validateSchema(s, true); err != nil {
			return fmt.Errorf("%s.%s: %w", f.Name, name, err)
		}
		if s.Editable {
			editable++
		}
	}
	if editable > maxEditableParameters {
		return fmt.Errorf("%s: at most %d parameters can be editable", f.Name, maxEditableParameters)
	}
	for _, name := range p.Required {
		if _, ok := p.Properties[name]; !ok {
			return fmt.Errorf("%s: required parameter %q is not defined", f.Name, name)
		}
	}
	return nil
}

func validateSchema(s adapterv1.ParameterSchema, top bool) error {
	switch {
	case len(s.Properties) > 0 || len(s.Required) > 0:
		return fmt.Errorf("nested objects are not supported")
	case s.Editable && (!top || s.Type == "array" || s.Format != ""):
		return fmt.Errorf("arrays and formatted strings cannot be editable")
	case (len(s.Enum) > 0 || s.Format != "" || s.MaxLength != 0) && s.Type != "string":
		return fmt.Errorf("enum, format and maxLength apply to strings only")
	case (s.Minimum != nil || s.Maximum != nil) && s.Type != "integer" && s.Type != "number":
		return fmt.Errorf("minimum and maximum apply to numbers only")
	case s.MaxLength < 0 || s.MaxItems < 0:
		return fmt.Errorf("limits must not be negative")
	case s.Format != "" && s.Format != adapterv1.ParameterFormatUser && s.Format != adapterv1.ParameterFormatMessage:
		return fmt.Errorf("unknown format %q", s.Format)
	case slices.Contains(s.Enum, ""):
		return fmt.Errorf("enum values must not be empty")
	}
	switch s.Type {
	case "string", "integer", "number", "boolean":
		if s.Items != nil || s.MaxItems != 0 {
			return fmt.Errorf("items and maxItems apply to arrays only")
		}
		return nil
	case "array":
		if !top || s.Items == nil || s.Items.Type == "array" {
			return fmt.Errorf("arrays need items of a simple type")
		}
		return validateSchema(*s.Items, false)
	}
	return fmt.Errorf("unsupported type %q", s.Type)
}

// parseArguments 按参数定义校验一次执行的参数；未声明的参数一律拒绝。
func parseArguments(f adapterv1.BotFunction, raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil || args == nil {
			return nil, fmt.Errorf("arguments must be a JSON object")
		}
		if _, err := dec.Token(); err != io.EOF {
			return nil, fmt.Errorf("arguments must be a single JSON object")
		}
	}
	var p adapterv1.ParameterSchema
	if f.Parameters != nil {
		p = *f.Parameters
	}
	for _, name := range slices.Sorted(maps.Keys(args)) {
		s, ok := p.Properties[name]
		if !ok {
			return nil, fmt.Errorf("unknown argument %q", name)
		}
		if err := checkValue(s, args[name]); err != nil {
			return nil, fmt.Errorf("argument %q: %w", name, err)
		}
	}
	for _, name := range p.Required {
		if _, ok := args[name]; !ok {
			return nil, fmt.Errorf("argument %q is required", name)
		}
	}
	return args, nil
}

func checkValue(s adapterv1.ParameterSchema, v any) error {
	switch s.Type {
	case "string":
		text, ok := v.(string)
		switch {
		case !ok:
			return fmt.Errorf("must be a string")
		case len(s.Enum) > 0 && !slices.Contains(s.Enum, text):
			return fmt.Errorf("must be one of %s", strings.Join(s.Enum, ", "))
		case s.MaxLength > 0 && utf8.RuneCountInString(text) > s.MaxLength:
			return fmt.Errorf("must be at most %d characters", s.MaxLength)
		case s.Format == adapterv1.ParameterFormatUser:
			_, _, err := fedid.ParseUser(text)
			return err
		case s.Format == adapterv1.ParameterFormatMessage:
			_, _, err := fedid.ParseULIDRef(text)
			return err
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("must be a boolean")
		}
	case "integer", "number":
		n, ok := v.(json.Number)
		if !ok {
			return fmt.Errorf("must be a number")
		}
		if s.Type == "integer" {
			if _, err := n.Int64(); err != nil {
				return fmt.Errorf("must be an integer")
			}
		}
		x, err := n.Float64()
		if err != nil {
			return fmt.Errorf("must be a number")
		}
		if (s.Minimum != nil && x < *s.Minimum) || (s.Maximum != nil && x > *s.Maximum) {
			return fmt.Errorf("is out of range")
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			return fmt.Errorf("must be an array")
		}
		if s.MaxItems > 0 && len(list) > s.MaxItems {
			return fmt.Errorf("must have at most %d items", s.MaxItems)
		}
		for _, item := range list {
			if err := checkValue(*s.Items, item); err != nil {
				return err
			}
		}
	}
	return nil
}

// parameterOrder 返回参数的显示顺序：必填的按定义顺序在前，其余按名称排序。
func parameterOrder(p *adapterv1.ParameterSchema) []string {
	if p == nil {
		return nil
	}
	out := slices.Clone(p.Required)
	for _, name := range slices.Sorted(maps.Keys(p.Properties)) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// muteUntil 返回从 now 起执行禁言的解除时间；零值表示一直。解除时间已经过去的禁言没有任何效果，返回错误而不是当作办好了。
func muteUntil(args map[string]any, now time.Time) (time.Time, error) {
	text, _ := args["muted_until"].(string)
	minutes, timed := args["minutes"].(json.Number)
	switch {
	case timed && text != "":
		return time.Time{}, fmt.Errorf("minutes and muted_until cannot be used together")
	case timed:
		n, err := minutes.Int64()
		return now.Add(time.Duration(n) * time.Minute).UTC().Truncate(time.Second), err
	case text == "":
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return t, fmt.Errorf("muted_until must be an RFC 3339 time")
	}
	if !t.After(now) {
		return t, errMuteOver
	}
	return t.UTC(), nil
}

// errMuteOver 表示说好的解除时间在执行之前就过了。
var errMuteOver = errors.New("muted_until has already passed")

// builtinEvent 把自带功能的参数整理成要在 now 定序的事件类型与内容；没有给出的群资料沿用当前值。
func builtinEvent(name string, room store.Room, args map[string]any, now time.Time) (eventType string, content json.RawMessage, err error) {
	raw := mustJSON(args)
	switch name {
	case fnKick, fnMute:
		var p adapterv1.GovernanceMemberPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", nil, fmt.Errorf("muted_until must be an RFC 3339 time")
		}
		if name == fnKick {
			return adapterv1.EventMemberKick, mustJSON(p), nil
		}
		p.MutedUntil = nil
		if p.Muted {
			until, err := muteUntil(args, now)
			if err != nil {
				return "", nil, err
			}
			p.MutedUntil = optionalTime(until)
		}
		return adapterv1.EventMemberMute, mustJSON(p), nil
	case fnInvite:
		target, _ := args["target"].(string)
		if _, _, err := fedid.ParseUser(target); err != nil {
			return "", nil, fmt.Errorf("invalid invite target %q", target)
		}
		return adapterv1.EventRoomInvite, mustJSON(protocol.InviteContent{Target: target}), nil
	case fnRedact:
		return adapterv1.EventMessageRedact, raw, nil
	case fnPins:
		return adapterv1.EventRoomPins, raw, nil
	case fnUpdate:
		p := adapterv1.RoomUpdatePayload{Name: room.Name, Topic: room.Topic, AvatarMediaID: room.AvatarMediaID}
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", nil, err
		}
		if strings.TrimSpace(p.Name) == "" {
			return "", nil, fmt.Errorf("name must not be empty")
		}
		return adapterv1.EventRoomUpdate, mustJSON(p), nil
	}
	return "", nil, fmt.Errorf("unknown function %q", name)
}

// span 用整的单位说出一段时长。
func span(minutes int64) string {
	switch {
	case minutes%(24*60) == 0:
		return fmt.Sprintf("%d 天", minutes/(24*60))
	case minutes%60 == 0:
		return fmt.Sprintf("%d 小时", minutes/60)
	}
	return fmt.Sprintf("%d 分钟", minutes)
}

// displayName 返回用户在本站显示的名字；取不到时用地址里的名称。
func (e *Engine) displayName(ctx context.Context, user string) string {
	name, domain, err := fedid.ParseUser(user)
	if err != nil {
		return user
	}
	if domain == e.domain {
		if u, err := e.site.GetLocalUser(ctx, name); err == nil && strings.TrimSpace(u.DisplayName) != "" {
			return singleLine(u.DisplayName, 64)
		}
		return name
	}
	var display string
	_ = e.store.View(ctx, func(tx store.Tx) error {
		if u, err := tx.GetUserMapping(ctx, user); err == nil {
			display = u.DisplayName
		}
		return nil
	})
	if display = singleLine(display, 64); display != "" {
		return display
	}
	return name
}

// functionPreview 是一次执行在卡片与记录里的说法。
type functionPreview struct {
	adapterv1.BotFunctionPreview
	// function 与 subject 是功能名称与这次操作的说法，见 CardContent。
	function, subject string
	// timed 表示操作有时长，从执行时起算。
	timed bool
	// done 是执行成功后的说明；站点功能由执行结果给出，此处为空。
	done string
}

// previewBuiltin 生成自带功能的标题、图片与明细。
func (e *Engine) previewBuiltin(ctx context.Context, name string, args map[string]any) functionPreview {
	var out functionPreview
	field := func(label, value string) {
		if value != "" {
			out.Fields = append(out.Fields, adapterv1.CardField{Label: label, Value: value})
		}
	}
	text := func(key string) string { v, _ := args[key].(string); return v }
	target := func() string {
		out.Image = &adapterv1.CardImage{User: text("target")}
		return "「" + e.displayName(ctx, text("target")) + "」"
	}
	switch name {
	case fnKick:
		who := target()
		out.function, out.subject = "请人离开", "请"+who+"离开"
		out.Title, out.Approve, out.done = out.subject+"？", "请出去", "已"+out.subject
		field("原因", text("reason"))
	case fnMute:
		who := target()
		if muted, _ := args["muted"].(bool); !muted {
			out.function, out.subject = "解除禁言", "解除"+who+"的禁言"
			out.Title, out.Approve, out.done = out.subject+"？", "解除禁言", "已"+out.subject
			break
		}
		out.function, out.subject = "禁言", "禁言"+who
		out.Title, out.Approve, out.done = out.subject+"？", "禁言", "已"+out.subject
		field("原因", text("reason"))
		if minutes, ok := args["minutes"].(json.Number); ok {
			n, _ := minutes.Int64()
			out.Title, out.Approve, out.timed = out.subject+span(n)+"？", "禁言 "+span(n), true
			break
		}
		until := adapterv1.CardField{Label: "解除时间", Value: "不自动解除"}
		if t, err := time.Parse(time.RFC3339, text("muted_until")); err == nil {
			until.Value, until.At = t.UTC().Format("2006-01-02 15:04")+" UTC", optionalTime(t.UTC())
		}
		out.Fields = append(out.Fields, until)
	case fnInvite:
		who := target()
		out.function, out.subject = "邀请成员", "邀请"+who+"加入"
		out.Title, out.Approve, out.done = out.subject+"？", "邀请加入", "已"+out.subject
		field("原因", text("reason"))
	case fnRedact:
		out.Title, out.done = "撤回一条消息", "撤回了一条消息"
	case fnPins:
		out.Title, out.done = "更换置顶消息", "更换了置顶消息"
	case fnUpdate:
		out.function, out.subject = "改聊天室资料", "改聊天室资料"
		out.Title, out.Approve, out.done = "改聊天室资料？", "修改", "聊天室资料已经改好"
		field("头像", text("avatar_media_id"))
	}
	return out
}
