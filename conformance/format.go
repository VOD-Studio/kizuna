package conformance

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// WriteJSON 将一致性测试报告以缩进 JSON 写入 w。
func WriteJSON(w io.Writer, report Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

// WriteText 将一致性测试报告以人类可读格式写入 w。
func WriteText(w io.Writer, report Report) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Kizuna Adapter Conformance Report (adapter %s)\n", report.AdapterVersion)
	fmt.Fprintf(&b, "Target:       %s\n", report.TargetURL)
	if len(report.Groups) > 0 {
		fmt.Fprintf(&b, "Groups:       %s\n", strings.Join(report.Groups, ", "))
	} else {
		fmt.Fprintf(&b, "Groups:       all\n")
	}
	if len(report.Capabilities) > 0 {
		fmt.Fprintf(&b, "Capabilities: %s\n", strings.Join(report.Capabilities, ", "))
	} else {
		fmt.Fprintf(&b, "Capabilities: (none)\n")
	}
	b.WriteString("\n")

	for _, r := range report.Results {
		tag := strings.ToUpper(string(r.Status))
		fmt.Fprintf(&b, "[%-4s] %-52s (%dms) %s\n", tag, r.ID, r.DurationMS, r.Description)
		if r.Reason != "" {
			fmt.Fprintf(&b, "       -> %s\n", r.Reason)
		}
	}

	verdict := "PASS"
	if !report.Passed() {
		verdict = "FAIL"
	}
	fmt.Fprintf(
		&b,
		"\nSummary: %s (total=%d, passed=%d, failed=%d, skipped=%d, duration=%dms)\n",
		verdict,
		report.Summary.Total,
		report.Summary.Passed,
		report.Summary.Failed,
		report.Summary.Skipped,
		report.DurationMS,
	)

	_, err := io.WriteString(w, b.String())
	return err
}
