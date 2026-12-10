package conformance

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// Run 使用默认注册的一致性测试用例集对目标站点执行黑盒验收。
func Run(ctx context.Context, cfg Config) (Report, error) {
	return RunCases(ctx, cfg, DefaultCases())
}

// RunCases 使用指定用例列表运行黑盒验收，按分组与能力开关过滤并汇总报告。
func RunCases(ctx context.Context, cfg Config, cases []Case) (Report, error) {
	if strings.TrimSpace(cfg.TargetURL) == "" {
		return Report{}, errors.New("conformance: TargetURL is required")
	}
	if strings.TrimSpace(cfg.Secret) == "" {
		return Report{}, errors.New("conformance: Secret is required")
	}

	knownGroups := make(map[string]bool)
	for _, g := range Groups(cases) {
		knownGroups[g] = true
	}
	groups := normalizeList(cfg.Groups)
	groupSet := make(map[string]bool, len(groups))
	for _, g := range groups {
		if !knownGroups[g] {
			return Report{}, fmt.Errorf("conformance: unknown group %q (available: %s)", g, strings.Join(Groups(cases), ", "))
		}
		groupSet[g] = true
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		httpClient = &http.Client{Timeout: timeout}
	}

	client := NewClient(cfg.TargetURL, cfg.Secret, httpClient)
	runID := cfg.RunID
	if runID == "" {
		runID = randomHex(6)
	}

	started := time.Now().UTC()

	// 未显式指定能力列表时，自动调用 GET /capabilities 探测站点能力。
	// 若探测失败，则保留错误原因：凡是依赖能力的用例不得静默跳过，必须标记失败，避免不可达目标假阳 PASS。
	var capProbeErr error
	activeCaps := cfg.Capabilities
	if activeCaps == nil {
		capsResp, _, err := client.GetCapabilities(ctx)
		if err != nil {
			capProbeErr = err
			activeCaps = []string{}
		} else {
			activeCaps = capsResp.Capabilities
		}
	}
	activeCaps = normalizeList(activeCaps)
	capSet := make(map[string]bool, len(activeCaps))
	for _, c := range activeCaps {
		capSet[c] = true
	}

	env := &Env{
		Config: cfg,
		Client: client,
		RunID:  runID,
	}

	report := Report{
		AdapterVersion: adapterv1.AdapterVersion,
		TargetURL:      strings.TrimRight(cfg.TargetURL, "/"),
		StartedAt:      started,
		Capabilities:   activeCaps,
		Groups:         groups,
		Results:        make([]Result, 0, len(cases)),
	}

	for _, tc := range cases {
		if len(groupSet) > 0 && !groupSet[tc.Group] {
			continue
		}

		if len(tc.Capabilities) > 0 && capProbeErr != nil {
			res := Result{
				ID:          tc.ID,
				Group:       tc.Group,
				Description: tc.Description,
				Status:      StatusFail,
				Reason:      fmt.Sprintf("failed to probe GET /capabilities: %v", capProbeErr),
			}
			report.Results = append(report.Results, res)
			report.Summary.Total++
			report.Summary.Failed++
			continue
		}

		missing := missingCapabilities(tc.Capabilities, capSet)
		if len(missing) > 0 {
			res := Result{
				ID:          tc.ID,
				Group:       tc.Group,
				Description: tc.Description,
				Status:      StatusSkip,
				Reason:      fmt.Sprintf("target missing required capabilities: %s", strings.Join(missing, ", ")),
			}
			report.Results = append(report.Results, res)
			report.Summary.Total++
			report.Summary.Skipped++
			continue
		}

		caseStart := time.Now()
		err := tc.Run(ctx, env)
		elapsed := time.Since(caseStart).Milliseconds()

		res := Result{
			ID:          tc.ID,
			Group:       tc.Group,
			Description: tc.Description,
			DurationMS:  elapsed,
		}
		var se skipError
		switch {
		case err == nil:
			res.Status = StatusPass
			report.Summary.Passed++
		case errors.As(err, &se):
			res.Status = StatusSkip
			res.Reason = se.reason
			report.Summary.Skipped++
		default:
			res.Status = StatusFail
			res.Reason = err.Error()
			report.Summary.Failed++
		}
		report.Summary.Total++
		report.Results = append(report.Results, res)
	}

	report.DurationMS = time.Since(started).Milliseconds()
	return report, nil
}

// Groups 返回给定用例集中去重排序后的全部分组名。
func Groups(cases []Case) []string {
	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, c := range cases {
		if !seen[c.Group] {
			seen[c.Group] = true
			out = append(out, c.Group)
		}
	}
	slices.Sort(out)
	return out
}

func missingCapabilities(required []string, available map[string]bool) []string {
	var missing []string
	for _, r := range required {
		if !available[r] {
			missing = append(missing, r)
		}
	}
	return missing
}

func normalizeList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
