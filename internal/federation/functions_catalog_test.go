package federation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/site"
)

func TestBotFunctionCatalogRequiresDeclaredSupport(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps []string
		body string
		want []string
	}{
		{name: "cards only", caps: []string{adapterv1.CapabilityExtCard}},
		{name: "functions only", caps: []string{adapterv1.CapabilityExtBotFunctions}},
		{
			name: "legacy custom only", caps: []string{adapterv1.CapabilityExtBotFunctions, adapterv1.CapabilityExtCard},
			body: `{"items":[{"name":"posts.create","title":"写草稿","risk":"confirm","scope":"site","ask":"local_user"}]}`,
			want: []string{"posts.create"},
		},
		{
			name: "explicitly empty", caps: []string{adapterv1.CapabilityExtBotFunctions, adapterv1.CapabilityExtCard},
			body: `{"builtins":[],"items":[]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := refsite.New(refsite.Options{Capabilities: tc.caps})
			mux := http.NewServeMux()
			mux.Handle("/", s.Handler())
			mux.HandleFunc("GET /bot-functions", func(w http.ResponseWriter, _ *http.Request) {
				if tc.body == "" {
					http.Error(w, "undeclared endpoint", http.StatusNotFound)
					return
				}
				_, _ = fmt.Fprint(w, tc.body)
			})
			e := catalogEngine(t, s.Secret(), mux)
			fs, err := e.functions(t.Context())
			if err != nil || fs == nil || len(fs) != len(tc.want) {
				t.Fatalf("functions = %+v, err = %v; want %v", fs, err, tc.want)
			}
			for i, f := range fs {
				if f.Name != tc.want[i] {
					t.Errorf("function %d = %q; want %q", i, f.Name, tc.want[i])
				}
			}
		})
	}
}

func TestBotFunctionCatalogAppliesLivePolicy(t *testing.T) {
	s := refsite.New(refsite.Options{})
	e := catalogEngine(t, s.Secret(), s.Handler())
	base := readCatalog(t, e)
	for _, name := range []string{fnKick, fnMute, fnRedact, fnPins, fnUpdate} {
		f, ok := findFunction(base, name)
		if !ok || f.Category == "" || f.Approval || f.Delegation || f.Revision != legacyCatalogRevision(t, f) {
			t.Fatalf("default refsite builtin %s = %+v", name, f)
		}
	}
	mute, _ := findFunction(base, fnMute)
	post := adapterv1.BotFunction{
		Name: "posts.create", Title: "写草稿", Category: " 博客\n 内容 ",
		Risk: adapterv1.FunctionRiskConfirm, Scope: adapterv1.FunctionScopeSite, Ask: adapterv1.FunctionAskLocalUser,
		Approval: true, Delegation: true, Revision: "site-supplied",
	}
	s.AddBotFunction(post, refsite.BotFunctionHandler{})
	spoofed := post
	spoofed.Name = fnKick
	s.AddBotFunction(spoofed, refsite.BotFunctionHandler{})

	allowed := []string{fnMute, post.Name, fnMute, "member.future"}
	s.SetBuiltinBotFunctions(allowed, []string{fnMute, fnKick, post.Name}, []string{fnKick, post.Name})
	approved := readCatalog(t, e)
	if len(approved) != 2 || approved[0].Name != fnMute || approved[1].Name != post.Name {
		t.Fatalf("only the listed builtin and the registered custom function should remain: %+v", approved)
	}
	if !approved[0].Approval || approved[0].Delegation || approved[0].Revision == mute.Revision {
		t.Fatalf("approval must change policy and revision, not grant delegation: %+v", approved[0])
	}
	if custom := approved[1]; custom.Category != "博客 内容" || custom.Approval || custom.Delegation || custom.Revision != legacyCatalogRevision(t, custom) {
		t.Fatalf("custom function must use safe display and definition fields only: %+v", custom)
	}

	s.SetBuiltinBotFunctions(allowed, []string{fnMute}, []string{fnMute})
	delegable := readCatalog(t, e)
	if !delegable[0].Delegation || delegable[0].Revision == approved[0].Revision || delegable[1].Revision != approved[1].Revision {
		t.Fatalf("delegation changes only the affected builtin revision: %+v", delegable)
	}

	post.Category = "站务"
	s.AddBotFunction(post, refsite.BotFunctionHandler{})
	s.SetBuiltinBotFunctions(nil, []string{fnMute}, []string{fnMute})
	customOnly := readCatalog(t, e)
	if len(customOnly) != 1 || customOnly[0].Name != post.Name || customOnly[0].Category != "站务" || customOnly[0].Revision != approved[1].Revision {
		t.Fatalf("disabled builtins stay hidden and category edits do not change revision: %+v", customOnly)
	}
}

func catalogEngine(t *testing.T, secret string, handler http.Handler) *Engine {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	e := &Engine{site: site.NewClient(srv.URL, secret, time.Second), log: slog.New(slog.DiscardHandler)}
	e.refreshCapabilities(t.Context())
	return e
}

func readCatalog(t *testing.T, e *Engine) []adapterv1.BotFunction {
	t.Helper()
	fs, err := e.functions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

// Legacy grant revisions were derived from this JSON shape before any policy fields existed.
func legacyCatalogRevision(t *testing.T, f adapterv1.BotFunction) string {
	t.Helper()
	raw, err := json.Marshal(struct {
		Name       string                     `json:"name"`
		Title      string                     `json:"title"`
		Parameters *adapterv1.ParameterSchema `json:"parameters,omitempty"`
		Risk       adapterv1.FunctionRisk     `json:"risk"`
		Scope      adapterv1.FunctionScope    `json:"scope"`
		Ask        adapterv1.FunctionAsk      `json:"ask"`
	}{Parameters: f.Parameters, Risk: f.Risk, Scope: f.Scope, Ask: f.Ask})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:6])
}
