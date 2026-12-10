// Package conformance 实现 Kizuna 适配接口的黑盒一致性测试套件。
//
// 任一站点实现适配接口后，可通过本包或 `kizuna conformance` CLI 对目标地址运行验收，
// 输出机器可读的 JSON 报告与人类可读的文本报告。
package conformance

import (
	"context"
	"net/http"
	"time"
)

// Status 表示单条一致性测试用例的执行结论。
type Status string

const (
	StatusPass Status = "pass"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
)

// Config 定义运行一致性测试套件所需的目标地址、鉴权与夹具参数。
type Config struct {
	// TargetURL 是待测站点适配接口的基址（不含尾部斜杠），必填。
	TargetURL string
	// Secret 是与待测站点约定的共享密钥，用于 Bearer 鉴权，必填。
	Secret string
	// RoomID 是待测站点中已存在的一个普通本地房间 ID，用于联邦开关、发件箱与查询用例。
	RoomID string
	// LocalUserID 是待测站点中已存在的一个普通本地用户 ID（非影子用户）。
	LocalUserID string
	// PendingTxnID 是可选的待确认本地消息事务 ID，配置后用于验证回声确认落定。
	PendingTxnID string
	// LoginProbeURL 是可选的登录验证端点 URL；配置后套件将验证普通用户可登录而影子用户被拒。
	LoginProbeURL string
	// SiteDomain 是待测站点在联邦中使用的域名；配置后套件验证 `<local_user_id>@<SiteDomain>` 能解析到本地用户（ADR-0007）。
	SiteDomain string
	// Groups 限定要执行的用例分组；为空表示执行全部分组。
	Groups []string
	// Capabilities 显式指定参与筛选的能力集合；为 nil 时由套件调用目标 GET /capabilities 自动探测。
	Capabilities []string
	// HTTPClient 允许注入自定义客户端；为空时使用带超时的默认客户端。
	HTTPClient *http.Client
	// Timeout 是单条 HTTP 请求超时；为零时默认 10 秒。
	Timeout time.Duration
	// RunID 是本次测试运行的唯一后缀，用于隔离多次验收产生的联邦 ID；为空时自动生成。
	RunID string
}

// Case 描述一条黑盒一致性测试用例。
type Case struct {
	// ID 是用例全局唯一标识符（格式：<group>.<name>）。
	ID string `json:"id"`
	// Group 是用例所属分组名称，用于按组筛选运行。
	Group string `json:"group"`
	// Description 是面向站点实现者的中文说明。
	Description string `json:"description"`
	// Capabilities 是执行该用例前目标站点必须声明的能力列表；空表示无额外能力依赖。
	Capabilities []string `json:"capabilities,omitempty"`
	// Run 执行黑盒断言；返回 nil 表示通过，返回 skipError 表示按条件跳过，其余错误表示失败。
	Run func(ctx context.Context, env *Env) error `json:"-"`
}

// Result 记录单条用例的执行结果与耗时。
type Result struct {
	// ID 是用例唯一标识。
	ID string `json:"id"`
	// Group 是用例所属分组。
	Group string `json:"group"`
	// Description 是用例中文说明。
	Description string `json:"description"`
	// Status 是执行结论（pass/fail/skip）。
	Status Status `json:"status"`
	// DurationMS 是该用例执行耗时（毫秒）。
	DurationMS int64 `json:"duration_ms"`
	// Reason 在失败或跳过时记录具体原因。
	Reason string `json:"reason,omitempty"`
}

// Summary 汇总整次一致性测试运行的结果计数。
type Summary struct {
	Total   int `json:"total"`
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}

// Report 是机器可读的完整一致性测试报告。
type Report struct {
	// AdapterVersion 是本次套件校验的适配接口版本（固定为 "v1"）。
	AdapterVersion string `json:"adapter_version"`
	// TargetURL 是本次验收的目标适配接口基址。
	TargetURL string `json:"target_url"`
	// StartedAt 是本次运行开始时间（RFC 3339 UTC）。
	StartedAt time.Time `json:"started_at"`
	// DurationMS 是本次运行总耗时（毫秒）。
	DurationMS int64 `json:"duration_ms"`
	// Capabilities 是本次筛选实际生效的能力列表。
	Capabilities []string `json:"capabilities"`
	// Groups 是本次筛选的分组列表（空表示全部）。
	Groups []string `json:"groups,omitempty"`
	// Summary 是按结论聚合的计数摘要。
	Summary Summary `json:"summary"`
	// Results 是按执行顺序记录的每条用例结果。
	Results []Result `json:"results"`
}

// Passed 在至少执行了一条用例且不存在失败用例时返回 true（跳过不视为失败）。
func (r Report) Passed() bool {
	return r.Summary.Total > 0 && r.Summary.Failed == 0
}

// Env 是注入每条测试用例的共享黑盒客户端与运行上下文。
type Env struct {
	Config Config
	Client *Client
	RunID  string
}

type skipError struct {
	reason string
}

func (e skipError) Error() string { return e.reason }

// Skip 返回一个标记当前用例因前置条件不满足而跳过的哨兵错误。
func Skip(reason string) error {
	return skipError{reason: reason}
}
