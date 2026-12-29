package federation

import (
	"slices"
	"strings"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

func TestNormalizeProfileBadges(t *testing.T) {
	in := []adapterv1.ProfileBadge{
		{Label: "  站长  ", Tone: adapterv1.ProfileBadgeToneAccent},
		{Label: "站长", Tone: adapterv1.ProfileBadgeToneDanger},
		{Label: "   "},
		{Label: "bad\nline", Tone: adapterv1.ProfileBadgeToneWarning},
		{Label: strings.Repeat("a", adapterv1.MaxProfileBadgeLabelBytes+1), Tone: adapterv1.ProfileBadgeToneNeutral},
		{Label: "管理员", Tone: "custom-unknown"},
		{Label: "版主", Tone: adapterv1.ProfileBadgeToneWarning},
		{Label: "巡查", Tone: adapterv1.ProfileBadgeToneDanger},
		{Label: "第五个超限", Tone: adapterv1.ProfileBadgeToneNeutral},
	}
	got := normalizeProfileBadges(in)
	want := []adapterv1.ProfileBadge{
		{Label: "站长", Tone: adapterv1.ProfileBadgeToneAccent},
		{Label: "管理员", Tone: ""},
		{Label: "版主", Tone: adapterv1.ProfileBadgeToneWarning},
		{Label: "巡查", Tone: adapterv1.ProfileBadgeToneDanger},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("normalizeProfileBadges() = %+v, want %+v", got, want)
	}
	if got := normalizeProfileBadges([]adapterv1.ProfileBadge{{Label: "  "}}); got != nil {
		t.Fatalf("expected nil for empty badges, got %+v", got)
	}
}
