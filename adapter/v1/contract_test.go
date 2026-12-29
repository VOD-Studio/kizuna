package adapterv1_test

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"gopkg.in/yaml.v3"
)

const openAPIPath = "../../api/adapter/v1/openapi.yaml"

type openAPIDoc struct {
	OpenAPI    string                    `yaml:"openapi"`
	Info       map[string]any            `yaml:"info"`
	Security   []map[string][]string     `yaml:"security"`
	Paths      map[string]map[string]any `yaml:"paths"`
	Webhooks   map[string]map[string]any `yaml:"webhooks"`
	Components openAPIComponents         `yaml:"components"`
}

type openAPIComponents struct {
	SecuritySchemes map[string]any           `yaml:"securitySchemes"`
	Parameters      map[string]openAPIParam  `yaml:"parameters"`
	Responses       map[string]any           `yaml:"responses"`
	Schemas         map[string]openAPISchema `yaml:"schemas"`
}

type openAPIParam struct {
	Name     string `yaml:"name"`
	In       string `yaml:"in"`
	Required bool   `yaml:"required"`
	Ref      string `yaml:"$ref"`
}

type openAPISchema struct {
	Type                 any                      `yaml:"type"`
	Format               string                   `yaml:"format"`
	Enum                 []string                 `yaml:"enum"`
	Required             []string                 `yaml:"required"`
	Properties           map[string]openAPISchema `yaml:"properties"`
	Items                *openAPISchema           `yaml:"items"`
	Ref                  string                   `yaml:"$ref"`
	AdditionalProperties any                      `yaml:"additionalProperties"`
}

func loadOpenAPI(t *testing.T) (openAPIDoc, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(openAPIPath)
	if err != nil {
		t.Fatalf("read %s: %v", openAPIPath, err)
	}
	var doc openAPIDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal structured openapi: %v", err)
	}
	var generic map[string]any
	if err := yaml.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("unmarshal generic openapi: %v", err)
	}
	return doc, generic
}

// TestAdapterPackageOnlyUsesStdlib 确保 adapter/v1 生产文件不依赖任何边车内部包或第三方依赖。
func TestAdapterPackageOnlyUsesStdlib(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(path, ".") {
				t.Errorf("%s imports non-stdlib package %q; adapter/v1 must stay stdlib-only", name, path)
			}
		}
	}
}

// TestOpenAPI31Structure 校验 OpenAPI 3.1 文档结构、引用完整、操作 ID 唯一与路径参数完备。
func TestOpenAPI31Structure(t *testing.T) {
	doc, generic := loadOpenAPI(t)

	if doc.OpenAPI != "3.1.0" {
		t.Fatalf("openapi version = %q, want 3.1.0", doc.OpenAPI)
	}
	if _, ok := doc.Components.SecuritySchemes["bearerAuth"]; !ok {
		t.Fatal("missing components.securitySchemes.bearerAuth")
	}
	if len(doc.Security) == 0 {
		t.Fatal("missing top-level security requirement")
	}
	if _, ok := doc.Webhooks["outboxEventPush"]; !ok {
		t.Fatal("missing optional webhook outboxEventPush")
	}

	// 检查 OpenAPI 3.1 不得残留 3.0 的 nullable 关键字，且所有 $ref 都能解析。
	walkNode(t, generic, "", func(path string, m map[string]any) {
		if _, hasNullable := m["nullable"]; hasNullable {
			t.Errorf("%s uses OpenAPI 3.0 keyword 'nullable'; use type array in OpenAPI 3.1", path)
		}
		if refVal, ok := m["$ref"].(string); ok {
			if !resolveLocalRef(generic, refVal) {
				t.Errorf("%s has dangling $ref %q", path, refVal)
			}
		}
	})

	// 检查所有 operationId 唯一，以及 path 参数声明完整。
	pathVarRe := regexp.MustCompile(`\{([^}]+)\}`)
	seenOpIDs := make(map[string]string)
	httpMethods := []string{"get", "put", "post", "delete", "patch", "head", "options"}

	checkOps := func(prefix string, container map[string]map[string]any, validatePathParams bool) {
		for route, item := range container {
			wantPathVars := make(map[string]bool)
			if validatePathParams {
				for _, match := range pathVarRe.FindAllStringSubmatch(route, -1) {
					wantPathVars[match[1]] = true
				}
			}
			for _, method := range httpMethods {
				rawOp, exists := item[method]
				if !exists {
					continue
				}
				opMap, ok := rawOp.(map[string]any)
				if !ok {
					t.Errorf("%s %s %s is not an object", prefix, method, route)
					continue
				}
				opID, _ := opMap["operationId"].(string)
				if opID == "" {
					t.Errorf("%s %s %s missing operationId", prefix, method, route)
				} else if prev, dup := seenOpIDs[opID]; dup {
					t.Errorf("duplicate operationId %q in %s and %s %s", opID, prev, method, route)
				} else {
					seenOpIDs[opID] = method + " " + route
				}

				if validatePathParams && len(wantPathVars) > 0 {
					declared := collectPathParams(doc, opMap)
					for v := range wantPathVars {
						if !declared[v] {
							t.Errorf("%s %s missing required path parameter %q", method, route, v)
						}
					}
				}
			}
		}
	}

	checkOps("paths", doc.Paths, true)
	checkOps("webhooks", doc.Webhooks, false)
}

// TestGoTypesMatchOpenAPISchemas 双向比对 adapter/v1 Go 类型包与 OpenAPI components.schemas。
func TestGoTypesMatchOpenAPISchemas(t *testing.T) {
	doc, _ := loadOpenAPI(t)

	enumRegistry := map[string][]string{
		"RoomKind": {
			string(adapterv1.RoomKindGroup),
			string(adapterv1.RoomKindDirect),
		},
		"CardKind": {string(adapterv1.CardKindGrant), string(adapterv1.CardKindConfirm)},
		"CardBlockType": {
			string(adapterv1.CardBlockText), string(adapterv1.CardBlockFields), string(adapterv1.CardBlockChecks), string(adapterv1.CardBlockChoice),
			string(adapterv1.CardBlockSwitch), string(adapterv1.CardBlockNumber), string(adapterv1.CardBlockInput),
		},
		"CardStatus": {
			string(adapterv1.CardPending), string(adapterv1.CardAnswering), string(adapterv1.CardApproved), string(adapterv1.CardRejected), string(adapterv1.CardDone),
			string(adapterv1.CardFailed), string(adapterv1.CardExpired), string(adapterv1.CardWithdrawn), string(adapterv1.CardRevoked),
		},
		"FunctionRisk":  {string(adapterv1.FunctionRiskWrite), string(adapterv1.FunctionRiskConfirm), string(adapterv1.FunctionRiskDanger)},
		"FunctionScope": {string(adapterv1.FunctionScopeRoom), string(adapterv1.FunctionScopeSite)},
		"FunctionAsk":   {string(adapterv1.FunctionAskRoomAdmin), string(adapterv1.FunctionAskLocalAdmin), string(adapterv1.FunctionAskLocalUser)},
		"JoinRule": {
			string(adapterv1.JoinRuleInvite),
			string(adapterv1.JoinRuleKnock),
			string(adapterv1.JoinRulePublic),
		},
		"KnockDecision": {
			string(adapterv1.KnockDecisionApprove),
			string(adapterv1.KnockDecisionReject),
		},
		"KnockResultStatus": {
			string(adapterv1.KnockResultRejected),
			string(adapterv1.KnockResultExpired),
		},
		"FederationRole": {
			string(adapterv1.FederationRoleNone),
			string(adapterv1.FederationRoleOwner),
			string(adapterv1.FederationRoleMirror),
		},
		"MemberRole": {
			string(adapterv1.MemberRoleOwner),
			string(adapterv1.MemberRoleAdmin),
			string(adapterv1.MemberRoleMember),
		},
		"MemberChangeAction": {
			string(adapterv1.MemberActionJoin),
			string(adapterv1.MemberActionLeave),
			string(adapterv1.MemberActionKick),
			string(adapterv1.MemberActionMute),
			string(adapterv1.MemberActionUnmute),
			string(adapterv1.MemberActionRole),
		},
		"ReactionAction": {
			string(adapterv1.ReactionActionAdd),
			string(adapterv1.ReactionActionRemove),
		},
		"EphemeralKind": {
			string(adapterv1.EphemeralKindTyping),
			string(adapterv1.EphemeralKindPresence),
			string(adapterv1.EphemeralKindDraft),
		},
		"MediaKind": {
			string(adapterv1.MediaKindImage),
			string(adapterv1.MediaKindVideo),
			string(adapterv1.MediaKindAudio),
			string(adapterv1.MediaKindVoice),
			string(adapterv1.MediaKindFile),
		},
		"ProfileBadgeTone": {
			string(adapterv1.ProfileBadgeToneNeutral),
			string(adapterv1.ProfileBadgeToneAccent),
			string(adapterv1.ProfileBadgeToneWarning),
			string(adapterv1.ProfileBadgeToneDanger),
		},
		"ErrorCode": {
			string(adapterv1.ErrorCodeInvalidRequest),
			string(adapterv1.ErrorCodeUnauthorized),
			string(adapterv1.ErrorCodeForbidden),
			string(adapterv1.ErrorCodeShadowUserForbidden),
			string(adapterv1.ErrorCodeNotFound),
			string(adapterv1.ErrorCodeConflict),
			string(adapterv1.ErrorCodeRoomArchived),
			string(adapterv1.ErrorCodeDMForbidden),
			string(adapterv1.ErrorCodeCapabilityUnsupported),
			string(adapterv1.ErrorCodeInternalError),
		},
	}

	structRegistry := map[string]reflect.Type{
		"ErrorDetail":                reflect.TypeFor[adapterv1.ErrorDetail](),
		"ErrorResponse":              reflect.TypeFor[adapterv1.ErrorResponse](),
		"CapabilitiesResponse":       reflect.TypeFor[adapterv1.CapabilitiesResponse](),
		"OutboxEvent":                reflect.TypeFor[adapterv1.OutboxEvent](),
		"OutboxResponse":             reflect.TypeFor[adapterv1.OutboxResponse](),
		"PushEventsRequest":          reflect.TypeFor[adapterv1.PushEventsRequest](),
		"PushEventsResponse":         reflect.TypeFor[adapterv1.PushEventsResponse](),
		"BotCommand":                 reflect.TypeFor[adapterv1.BotCommand](),
		"BotCommandListResponse":     reflect.TypeFor[adapterv1.BotCommandListResponse](),
		"ProfileBadge":               reflect.TypeFor[adapterv1.ProfileBadge](),
		"UpsertShadowUserRequest":    reflect.TypeFor[adapterv1.UpsertShadowUserRequest](),
		"ShadowUser":                 reflect.TypeFor[adapterv1.ShadowUser](),
		"ShadowUserListResponse":     reflect.TypeFor[adapterv1.ShadowUserListResponse](),
		"AnonymizeShadowUserRequest": reflect.TypeFor[adapterv1.AnonymizeShadowUserRequest](),
		"UpsertMirrorRoomRequest":    reflect.TypeFor[adapterv1.UpsertMirrorRoomRequest](),
		"MirrorRoom":                 reflect.TypeFor[adapterv1.MirrorRoom](),
		"RoomAccessPolicy":           reflect.TypeFor[adapterv1.RoomAccessPolicy](),
		"RoomPins":                   reflect.TypeFor[adapterv1.RoomPins](),
		"RoomProfileState":           reflect.TypeFor[adapterv1.RoomProfileState](),
		"UpdateRoomStateRequest":     reflect.TypeFor[adapterv1.UpdateRoomStateRequest](),
		"RoomUpdatePayload":          reflect.TypeFor[adapterv1.RoomUpdatePayload](),
		"RoomAccessPayload":          reflect.TypeFor[adapterv1.RoomAccessPayload](),
		"MirrorRoomListResponse":     reflect.TypeFor[adapterv1.MirrorRoomListResponse](),
		"WriteMessageRequest":        reflect.TypeFor[adapterv1.WriteMessageRequest](),
		"Mentions":                   reflect.TypeFor[adapterv1.Mentions](),
		"ResolvedMentionUser":        reflect.TypeFor[adapterv1.ResolvedMentionUser](),
		"ResolvedMentions":           reflect.TypeFor[adapterv1.ResolvedMentions](),
		"ForwardedInfo":              reflect.TypeFor[adapterv1.ForwardedInfo](),
		"CardContent":                reflect.TypeFor[adapterv1.CardContent](),
		"CardState":                  reflect.TypeFor[adapterv1.CardState](),
		"CardImage":                  reflect.TypeFor[adapterv1.CardImage](),
		"CardBlock":                  reflect.TypeFor[adapterv1.CardBlock](),
		"CardField":                  reflect.TypeFor[adapterv1.CardField](),
		"CardContinue":               reflect.TypeFor[adapterv1.CardContinue](),
		"CardOption":                 reflect.TypeFor[adapterv1.CardOption](),
		"CardAction":                 reflect.TypeFor[adapterv1.CardAction](),
		"CardAnswerers":              reflect.TypeFor[adapterv1.CardAnswerers](),
		"CardAnswerContent":          reflect.TypeFor[adapterv1.CardAnswerContent](),
		"CardResult":                 reflect.TypeFor[adapterv1.CardResult](),
		"BotFunction":                reflect.TypeFor[adapterv1.BotFunction](),
		"ParameterSchema":            reflect.TypeFor[adapterv1.ParameterSchema](),
		"BotFunctionListResponse":    reflect.TypeFor[adapterv1.BotFunctionListResponse](),
		"BotFunctionCall":            reflect.TypeFor[adapterv1.BotFunctionCall](),
		"BotFunctionPreview":         reflect.TypeFor[adapterv1.BotFunctionPreview](),
		"BotFunctionResult":          reflect.TypeFor[adapterv1.BotFunctionResult](),
		"AckMessageRequest":          reflect.TypeFor[adapterv1.AckMessageRequest](),
		"RejectMessageRequest":       reflect.TypeFor[adapterv1.RejectMessageRequest](),
		"MessageRecord":              reflect.TypeFor[adapterv1.MessageRecord](),
		"MessageListResponse":        reflect.TypeFor[adapterv1.MessageListResponse](),
		"EditMessageRequest":         reflect.TypeFor[adapterv1.EditMessageRequest](),
		"RedactMessageRequest":       reflect.TypeFor[adapterv1.RedactMessageRequest](),
		"SetReactionRequest":         reflect.TypeFor[adapterv1.SetReactionRequest](),
		"ReactionMedia":              reflect.TypeFor[adapterv1.ReactionMedia](),
		"ReactionRecord":             reflect.TypeFor[adapterv1.ReactionRecord](),
		"MemberChangeRequest":        reflect.TypeFor[adapterv1.MemberChangeRequest](),
		"RoomMember":                 reflect.TypeFor[adapterv1.RoomMember](),
		"RoomMemberListResponse":     reflect.TypeFor[adapterv1.RoomMemberListResponse](),
		"UpdateReadReceiptRequest":   reflect.TypeFor[adapterv1.UpdateReadReceiptRequest](),
		"ReadReceipt":                reflect.TypeFor[adapterv1.ReadReceipt](),
		"EphemeralEventRequest":      reflect.TypeFor[adapterv1.EphemeralEventRequest](),
		"UserPrivacySettings":        reflect.TypeFor[adapterv1.UserPrivacySettings](),
		"LocalUser":                  reflect.TypeFor[adapterv1.LocalUser](),
		"Room":                       reflect.TypeFor[adapterv1.Room](),
		"RoomListResponse":           reflect.TypeFor[adapterv1.RoomListResponse](),
		"EnableFederationRequest":    reflect.TypeFor[adapterv1.EnableFederationRequest](),
		"InviteRemoteUserRequest":    reflect.TypeFor[adapterv1.InviteRemoteUserRequest](),
		"InvitationRecord":           reflect.TypeFor[adapterv1.InvitationRecord](),
		"OpenDirectMessageRequest":   reflect.TypeFor[adapterv1.OpenDirectMessageRequest](),
		"TextMessageContent":         reflect.TypeFor[adapterv1.TextMessageContent](),
		"RoomFederatedPayload":       reflect.TypeFor[adapterv1.RoomFederatedPayload](),
		"RoomUnfederatedPayload":     reflect.TypeFor[adapterv1.RoomUnfederatedPayload](),
		"RoomInvitePayload":          reflect.TypeFor[adapterv1.RoomInvitePayload](),
		"MemberChangePayload":        reflect.TypeFor[adapterv1.MemberChangePayload](),
		"MediaThumbnail":             reflect.TypeFor[adapterv1.MediaThumbnail](),
		"MediaItem":                  reflect.TypeFor[adapterv1.MediaItem](),
		"MediaMessageContent":        reflect.TypeFor[adapterv1.MediaMessageContent](),
		"StickerContent":             reflect.TypeFor[adapterv1.StickerContent](),
		"MessageEditPayload":         reflect.TypeFor[adapterv1.MessageEditPayload](),
		"MessageRedactPayload":       reflect.TypeFor[adapterv1.MessageRedactPayload](),
		"ReactionSetPayload":         reflect.TypeFor[adapterv1.ReactionSetPayload](),
		"PatContent":                 reflect.TypeFor[adapterv1.PatContent](),
		"PollOption":                 reflect.TypeFor[adapterv1.PollOption](),
		"PollOptionTally":            reflect.TypeFor[adapterv1.PollOptionTally](),
		"PollCreateContent":          reflect.TypeFor[adapterv1.PollCreateContent](),
		"PollVoteContent":            reflect.TypeFor[adapterv1.PollVoteContent](),
		"PollCloseContent":           reflect.TypeFor[adapterv1.PollCloseContent](),
		"ReadAdvancePayload":         reflect.TypeFor[adapterv1.ReadAdvancePayload](),
		"UserProfilePayload":         reflect.TypeFor[adapterv1.UserProfilePayload](),
		"UserDeletedPayload":         reflect.TypeFor[adapterv1.UserDeletedPayload](),
		"GovernanceMemberPayload":    reflect.TypeFor[adapterv1.GovernanceMemberPayload](),
		"RoomInviteRevokePayload":    reflect.TypeFor[adapterv1.RoomInviteRevokePayload](),
		"KnockRequest":               reflect.TypeFor[adapterv1.KnockRequest](),
		"KnockResultRequest":         reflect.TypeFor[adapterv1.KnockResultRequest](),
		"RoomKnockDecisionPayload":   reflect.TypeFor[adapterv1.RoomKnockDecisionPayload](),
		"ContinueRoomRequest":        reflect.TypeFor[adapterv1.ContinueRoomRequest](),
		"SetRoomSuccessorRequest":    reflect.TypeFor[adapterv1.SetRoomSuccessorRequest](),
		"RoomTransferPayload":        reflect.TypeFor[adapterv1.RoomTransferPayload](),
		"RoomTombstonePayload":       reflect.TypeFor[adapterv1.RoomTombstonePayload](),
		"DMOpenPayload":              reflect.TypeFor[adapterv1.DMOpenPayload](),
		"EphemeralOutboxPayload":     reflect.TypeFor[adapterv1.EphemeralOutboxPayload](),
	}

	// 1. 确保 OpenAPI 中不存在未在 Go 类型包中映射的 schema。
	for name := range doc.Components.Schemas {
		_, isEnum := enumRegistry[name]
		_, isStruct := structRegistry[name]
		if !isEnum && !isStruct {
			t.Errorf("OpenAPI schema %q has no corresponding Go type in adapter/v1", name)
		}
	}

	// 2. 校验每个枚举 schema 与 Go 常量集合完全一致。
	for name, goValues := range enumRegistry {
		schema, ok := doc.Components.Schemas[name]
		if !ok {
			t.Errorf("Go enum %q missing from OpenAPI components.schemas", name)
			continue
		}
		want := slices.Clone(goValues)
		got := slices.Clone(schema.Enum)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(want, got) {
			t.Errorf("enum %q mismatch: OpenAPI=%v, Go=%v", name, schema.Enum, goValues)
		}
	}

	// 3. 校验每个 struct 的字段名、必填性、类型与 OpenAPI 完全一致。
	for name, goType := range structRegistry {
		schema, ok := doc.Components.Schemas[name]
		if !ok {
			t.Errorf("Go struct %q missing from OpenAPI components.schemas", name)
			continue
		}
		if schemaTypeName(schema.Type) != "object" {
			t.Errorf("OpenAPI schema %q type = %v, want object", name, schema.Type)
			continue
		}

		requiredSet := make(map[string]bool, len(schema.Required))
		for _, r := range schema.Required {
			requiredSet[r] = true
			if _, exists := schema.Properties[r]; !exists {
				t.Errorf("OpenAPI schema %q required field %q not declared in properties", name, r)
			}
		}

		seenGoFields := make(map[string]bool, goType.NumField())
		for _, field := range reflect.VisibleFields(goType) {
			if !field.IsExported() || field.Anonymous {
				continue
			}
			jsonName, optional := parseJSONTag(field.Tag.Get("json"))
			if jsonName == "" || jsonName == "-" {
				t.Errorf("Go struct %s.%s missing explicit json tag", name, field.Name)
				continue
			}
			seenGoFields[jsonName] = true

			prop, exists := schema.Properties[jsonName]
			if !exists {
				t.Errorf("Go field %s.%s (json:%q) missing from OpenAPI schema %q", name, field.Name, jsonName, name)
				continue
			}

			wantRequired := !optional
			gotRequired := requiredSet[jsonName]
			if wantRequired != gotRequired {
				t.Errorf("required mismatch on %s.%s: OpenAPI required=%v, Go optional=%v", name, jsonName, gotRequired, optional)
			}

			verifyFieldType(t, name+"."+jsonName, field.Type, prop)
		}

		for propName := range schema.Properties {
			if !seenGoFields[propName] {
				t.Errorf("OpenAPI property %s.%s missing from Go struct %s", name, propName, name)
			}
		}
	}
}

func verifyFieldType(t *testing.T, path string, goType reflect.Type, schema openAPISchema) {
	t.Helper()

	// 先处理指向可空类型的指针（如 *time.Time）。
	isPtr := false
	if goType.Kind() == reflect.Pointer {
		isPtr = true
		goType = goType.Elem()
	}

	if schema.Ref != "" {
		wantName := filepath.Base(schema.Ref)
		if goType.Name() != wantName {
			t.Errorf("%s: OpenAPI $ref %q expects Go type %q, got %q", path, schema.Ref, wantName, goType.Name())
		}
		return
	}

	baseType, nullable := parseSchemaType(schema.Type)
	if nullable && !isPtr {
		t.Errorf("%s: OpenAPI schema allows null (%v) but Go type %s is not a pointer", path, schema.Type, goType)
	}
	if !nullable && isPtr {
		t.Errorf("%s: Go type is pointer *%s but OpenAPI schema does not allow null (%v)", path, goType, schema.Type)
	}

	timeType := reflect.TypeFor[time.Time]()
	rawJSONType := reflect.TypeFor[json.RawMessage]()

	switch {
	case goType == timeType:
		if baseType != "string" || schema.Format != "date-time" {
			t.Errorf("%s: Go time.Time expects OpenAPI string(date-time), got type=%q format=%q", path, baseType, schema.Format)
		}
	case goType == rawJSONType:
		if baseType != "object" && schema.Type != nil { // 省略 type 表示任意 JSON 值。
			t.Errorf("%s: Go json.RawMessage expects OpenAPI object, got type=%q", path, baseType)
		}
	case goType.Kind() == reflect.String:
		if baseType != "string" {
			t.Errorf("%s: Go string expects OpenAPI string, got %q", path, baseType)
		}
	case goType.Kind() == reflect.Bool:
		if baseType != "boolean" {
			t.Errorf("%s: Go bool expects OpenAPI boolean, got %q", path, baseType)
		}
	case goType.Kind() == reflect.Int64:
		if baseType != "integer" || schema.Format != "int64" {
			t.Errorf("%s: Go int64 expects OpenAPI integer(int64), got type=%q format=%q", path, baseType, schema.Format)
		}
	case goType.Kind() == reflect.Int:
		if baseType != "integer" {
			t.Errorf("%s: Go int expects OpenAPI integer, got %q", path, baseType)
		}
	case goType.Kind() == reflect.Float64:
		if baseType != "number" {
			t.Errorf("%s: Go float64 expects OpenAPI number, got %q", path, baseType)
		}
	case goType.Kind() == reflect.Map:
		if baseType != "object" || schema.AdditionalProperties == nil {
			t.Errorf("%s: Go map expects OpenAPI object with additionalProperties, got %q", path, baseType)
		}
	case goType.Kind() == reflect.Slice:
		if baseType != "array" || schema.Items == nil {
			t.Errorf("%s: Go slice expects OpenAPI array with items, got type=%q", path, baseType)
			return
		}
		verifyFieldType(t, path+"[]", goType.Elem(), *schema.Items)
	default:
		t.Errorf("%s: unsupported Go type %s against OpenAPI type %v", path, goType, schema.Type)
	}
}

func parseJSONTag(tag string) (string, bool) {
	if tag == "" {
		return "", false
	}
	parts := strings.Split(tag, ",")
	return parts[0], slices.Contains(parts[1:], "omitempty") || slices.Contains(parts[1:], "omitzero")
}

func schemaTypeName(v any) string {
	s, _ := parseSchemaType(v)
	return s
}

func parseSchemaType(v any) (string, bool) {
	switch tv := v.(type) {
	case string:
		return tv, false
	case []any:
		var primary string
		nullable := false
		for _, elem := range tv {
			s, _ := elem.(string)
			if s == "null" {
				nullable = true
			} else if primary == "" {
				primary = s
			}
		}
		return primary, nullable
	default:
		return "", false
	}
}

func walkNode(t *testing.T, node any, path string, visit func(string, map[string]any)) {
	t.Helper()
	switch n := node.(type) {
	case map[string]any:
		visit(path, n)
		for k, v := range n {
			walkNode(t, v, path+"/"+k, visit)
		}
	case []any:
		for _, elem := range n {
			walkNode(t, elem, path+"[]", visit)
		}
	}
}

func resolveLocalRef(root map[string]any, ref string) bool {
	if !strings.HasPrefix(ref, "#/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var curr any = root
	for _, p := range parts {
		m, ok := curr.(map[string]any)
		if !ok {
			return false
		}
		next, exists := m[p]
		if !exists {
			return false
		}
		curr = next
	}
	return true
}

func collectPathParams(doc openAPIDoc, opMap map[string]any) map[string]bool {
	out := make(map[string]bool)
	rawParams, _ := opMap["parameters"].([]any)
	for _, item := range rawParams {
		pm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if ref, ok := pm["$ref"].(string); ok {
			key := filepath.Base(ref)
			if p, exists := doc.Components.Parameters[key]; exists && p.In == "path" && p.Required {
				out[p.Name] = true
			}
			continue
		}
		inVal, _ := pm["in"].(string)
		reqVal, _ := pm["required"].(bool)
		nameVal, _ := pm["name"].(string)
		if inVal == "path" && reqVal && nameVal != "" {
			out[nameVal] = true
		}
	}
	return out
}
