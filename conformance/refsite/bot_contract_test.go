package refsite_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
)

func TestRefSiteBotPolicyConformance(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{name: "reference site"},
		{name: "legacy", body: `{"items":[]}`},
		{name: "null is not an empty list", body: `{"items":[],"builtins":null}`, want: "builtins must be an array"},
		{name: "unknown builtin", body: `{"items":[],"builtins":["member.future"]}`, want: `builtins contains unavailable or duplicate built-in function "member.future"`},
		{name: "duplicate builtin", body: `{"items":[],"builtins":["member.mute","member.mute"]}`, want: `builtins contains unavailable or duplicate built-in function "member.mute"`},
		{name: "approval cannot activate a builtin", body: `{"items":[],"builtins":[],"approval":["member.mute"]}`, want: `approval contains unavailable or duplicate built-in function "member.mute"`},
		{name: "delegation cannot target a custom function", body: `{"items":[],"builtins":["member.mute"],"delegation":["posts.create"]}`, want: `delegation contains unavailable or duplicate built-in function "posts.create"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := refsite.New(refsite.Options{})
			mute := []string{adapterv1.BotFunctionMemberMute}
			s.SetBuiltinBotFunctions(mute, mute, mute)
			mux := http.NewServeMux()
			mux.Handle("/", s.Handler())
			if tc.body != "" {
				mux.HandleFunc("GET /bot-functions", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, tc.body) })
			}
			srv := httptest.NewServer(mux)
			defer srv.Close()
			cases := conformance.DefaultCases()
			i := slices.IndexFunc(cases, func(c conformance.Case) bool { return c.ID == "bots.functions_listed" })
			if i < 0 {
				t.Fatal("bot catalog case is missing")
			}
			report, err := conformance.RunCases(t.Context(), conformance.Config{
				TargetURL: srv.URL, Secret: s.Secret(), RoomID: refsite.DefaultRoomID, LocalUserID: refsite.DefaultLocalUserID,
			}, cases[i:i+1])
			if err != nil {
				t.Fatal(err)
			}
			result := report.Results[0]
			if tc.want == "" {
				if result.Status != conformance.StatusPass {
					t.Fatalf("catalog case = %+v, want PASS", result)
				}
			} else if result.Status != conformance.StatusFail || !strings.Contains(result.Reason, tc.want) {
				t.Fatalf("catalog case = %+v, want failure containing %q", result, tc.want)
			}
		})
	}
}

func TestRefSiteBotFunctionEmptyAllowlistAndHumanActor(t *testing.T) {
	s := refsite.New(refsite.Options{})
	s.SetBuiltinBotFunctions(nil, nil, nil)
	const name = "posts.create"
	s.AddBotFunction(adapterv1.BotFunction{
		Name: name, Title: "写草稿", Scope: adapterv1.FunctionScopeSite,
		Risk: adapterv1.FunctionRiskConfirm, Ask: adapterv1.FunctionAskLocalUser,
	}, refsite.BotFunctionHandler{})
	if err := s.AddLocalBot("bot", "Bot"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	client := conformance.NewClient(srv.URL, s.Secret(), srv.Client())
	catalog, _, err := client.ListBotFunctions(t.Context())
	if err != nil || catalog.Builtins == nil || len(catalog.Builtins) != 0 || len(catalog.Items) != 1 || catalog.Items[0].Name != name {
		t.Fatalf("refsite must advertise an explicit empty builtin list and its custom function: %+v, %v", catalog, err)
	}
	call := adapterv1.BotFunctionCall{
		CallID: "01J9Z8CD000000000000000000@site-b.example", BotFederationID: "bot@site-b.example",
		ActorLocalUserID: "bot", LocalRoomID: refsite.DefaultRoomID, Arguments: json.RawMessage(`{}`),
	}
	for _, step := range []string{"preview", "execute"} {
		res, err := client.Do(t.Context(), http.MethodPost, "/bot-functions/"+name+"/"+step, call)
		if err != nil || res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s as a login-enabled bot = %d, %v; want 403", step, res.StatusCode, err)
		}
	}
}

func TestRefSiteDelegatedCardConformance(t *testing.T) {
	s := refsite.New(refsite.Options{})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	report, err := conformance.Run(t.Context(), conformance.Config{
		TargetURL: srv.URL, Secret: s.Secret(), Groups: []string{"cards"},
	})
	if err != nil || report.Summary.Passed != 1 || !report.Passed() {
		t.Fatalf("cards conformance: %+v, %v", report.Results, err)
	}
}
