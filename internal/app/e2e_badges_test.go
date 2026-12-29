package app_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
)

func findShadowUser(n *node, fedID string) (adapterv1.ShadowUser, error) {
	page, err := n.site.ListShadowUsers(context.Background(), "", 100)
	if err != nil {
		return adapterv1.ShadowUser{}, err
	}
	for _, u := range page.Items {
		if u.FederationID == fedID {
			return u, nil
		}
	}
	return adapterv1.ShadowUser{}, fmt.Errorf("shadow user %s not found", fedID)
}

func TestE2E_ProfileBadgesSync(t *testing.T) {
	a := newNode(t, "site-a", true)
	b := newNode(t, "site-b", true)
	alice := refsite.DefaultLocalUserID
	bob := refsite.DefaultLocalUserID

	aliceBadges := []adapterv1.ProfileBadge{
		{Label: "站长", Tone: adapterv1.ProfileBadgeToneAccent},
		{Label: "超管", Tone: adapterv1.ProfileBadgeToneWarning},
	}
	bobBadges := []adapterv1.ProfileBadge{
		{Label: "版主", Tone: adapterv1.ProfileBadgeToneNeutral},
	}
	if err := a.ref.SetLocalUserBadges(alice, aliceBadges, false); err != nil {
		t.Fatalf("set alice badges: %v", err)
	}
	if err := b.ref.SetLocalUserBadges(bob, bobBadges, false); err != nil {
		t.Fatalf("set bob badges: %v", err)
	}

	setupPairAndFederatedRoom(t, a, b)

	// 初始建影时，两站均应从对端 profile 接口拉到各自的站点身份徽标。
	eventually(t, "site B sees site A badges on shadow user", func() error {
		shadow, err := findShadowUser(b, a.user(alice))
		if err != nil {
			return err
		}
		if !slices.Equal(shadow.Badges, aliceBadges) {
			return fmt.Errorf("got badges %+v, want %+v", shadow.Badges, aliceBadges)
		}
		return nil
	})
	eventually(t, "site A sees site B badges on shadow user", func() error {
		shadow, err := findShadowUser(a, b.user(bob))
		if err != nil {
			return err
		}
		if !slices.Equal(shadow.Badges, bobBadges) {
			return fmt.Errorf("got badges %+v, want %+v", shadow.Badges, bobBadges)
		}
		return nil
	})

	// 站点 A 变更徽标后通过 kizuna.user.profile 实时推送到站点 B。
	updatedAliceBadges := []adapterv1.ProfileBadge{
		{Label: "管理员", Tone: adapterv1.ProfileBadgeToneDanger},
	}
	if err := a.ref.SetLocalUserBadges(alice, updatedAliceBadges, true); err != nil {
		t.Fatalf("update alice badges: %v", err)
	}
	eventually(t, "site B sees updated badges from site A", func() error {
		shadow, err := findShadowUser(b, a.user(alice))
		if err != nil {
			return err
		}
		if !slices.Equal(shadow.Badges, updatedAliceBadges) {
			return fmt.Errorf("got badges %+v, want %+v", shadow.Badges, updatedAliceBadges)
		}
		return nil
	})

	// 清空徽标后对端也应清空。
	if err := a.ref.SetLocalUserBadges(alice, nil, true); err != nil {
		t.Fatalf("clear alice badges: %v", err)
	}
	eventually(t, "site B clears badges when site A sends empty badges", func() error {
		shadow, err := findShadowUser(b, a.user(alice))
		if err != nil {
			return err
		}
		if len(shadow.Badges) != 0 {
			return fmt.Errorf("expected empty badges, got %+v", shadow.Badges)
		}
		return nil
	})
}
