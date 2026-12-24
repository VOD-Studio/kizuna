package federation

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// TestCleanBotCommands 验证来自对端的清单在进入站点界面前去掉不合规与重复的名称，并截短过长的文字。
func TestCleanBotCommands(t *testing.T) {
	got := cleanBotCommands([]adapterv1.BotCommand{
		{Name: "roll", Aliases: []string{"骰子", "roll", "a b", ""}, Description: "掷\n骰子\x1b", Source: "工具", RequiresMention: true},
		{Name: "/evil"}, {Name: "two words"}, {Name: ""}, {Name: "\xff"}, {Name: strings.Repeat("x", adapterv1.MaxBotCommandNameBytes+1)},
		{Name: "骰子"},
		{Name: "long", Description: strings.Repeat("长", 300)},
	})
	want := []adapterv1.BotCommand{
		{Name: "roll", Aliases: []string{"骰子"}, Description: "掷 骰子", Source: "工具", RequiresMention: true},
		{Name: "long", Description: strings.Repeat("长", adapterv1.MaxBotCommandDescriptionBytes/3)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cleanBotCommands = %+v\nwant %+v", got, want)
	}
	many := make([]adapterv1.BotCommand, adapterv1.MaxBotCommands+5)
	for i := range many {
		many[i].Name = fmt.Sprintf("c%d", i)
	}
	if got := cleanBotCommands(many); len(got) != adapterv1.MaxBotCommands {
		t.Fatalf("len = %d", len(got))
	}
	if cleanBotCommands(nil) == nil {
		t.Fatal("empty list must not be nil")
	}
}
