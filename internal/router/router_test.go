package router

import (
	"reflect"
	"testing"

	"kapell/internal/domain"
)

func TestIntentRecognizesSourcePaths(t *testing.T) {
	for _, objective := range []string{"Explain clamp in lib/value.zig.", "Почему код в value.rb работает так?", "Explain src/main.cpp"} {
		kind, _ := Intent(objective)
		if kind != "architecture" {
			t.Errorf("%q classified as %s", objective, kind)
		}
	}
}

func TestRankEligibilityAndSubscriptionPriority(t *testing.T) {
	model := domain.Model{ID: "test", Kinds: []string{"planning"}, Context: 2000, Quality: 100}
	sub := Candidate{Name: "subscription", Model: model}
	local := Candidate{Name: "local", Model: model, Caps: domain.Capabilities{Tier: 2}}
	wrong := Candidate{Name: "wrong-task", Model: domain.Model{Kinds: []string{"code_editing"}}}
	small := Candidate{Name: "small", Model: domain.Model{Context: 20}}
	ranked := Rank([]Candidate{wrong, small, local, sub}, "planning", false, false, 1000, 1)
	if !reflect.DeepEqual([]string{ranked[0].Name, ranked[1].Name}, []string{"subscription", "local"}) || len(ranked) != 2 {
		t.Fatalf("ranked=%+v", ranked)
	}
	if ranked := Rank([]Candidate{sub, local}, "planning", true, false, 1000, 1); len(ranked) != 0 {
		t.Fatal(ranked)
	}
}

func TestEconomyRouting(t *testing.T) {
	items := []Candidate{}
	for _, id := range []string{"gpt-6.3-Astra", "default", "new-unknown", luna56, luna6, sol6, sol62} {
		items = append(items, Candidate{Transport: "app-server", Model: domain.Model{
			ID: id, Efforts: []string{"low", "medium", "high", "max", "ultra", "persistent"},
		}})
	}
	for _, tc := range []struct {
		kind, model, effort string
		complexity          int
	}{
		{"classification", luna56, "low", 1}, {"summarization", luna56, "low", 1}, {"text", luna6, "low", 1},
		{"planning", sol62, "medium", 2}, {"code_editing", sol6, "low", 1},
		{"code_generation", sol62, "medium", 3}, {"code_review", sol62, "medium", 2}, {"architecture", sol62, "high", 3},
	} {
		got := Select(items, domain.RoutingPolicy{}, "", tc.kind, false, false, 0, max(1, tc.complexity), 0)
		if len(got) != 2 || got[0].Model.ID != tc.model || got[0].Effort != tc.effort {
			t.Errorf("%s: %+v", tc.kind, got)
		}
	}
	quality := domain.RoutingPolicy{Policy: "quality", MaxAutomaticReasoningEffort: "medium", AllowPremiumModels: true, AllowPremiumFallback: true}
	if got := Select(items[:3], quality, "", "architecture", false, false, 0, 3, 10); len(got) != 0 {
		t.Fatalf("unsafe fallback: %+v", got)
	}
	if got := Select(items, quality, items[0].Model.ID, "architecture", false, false, 0, 3, 10); len(got) != 1 || got[0].Effort != "medium" {
		t.Fatalf("explicit override: %+v", got)
	}
	items[3].Model.Efforts = []string{"max", "ultra", "persistent"}
	if got := Select(items[3:4], quality, "", "text", false, false, 0, 1, 0); len(got) != 0 {
		t.Fatalf("unbounded effort fallback: %+v", got)
	}
}

func TestProjectContinuationAndReadOnlyRequests(t *testing.T) {
	for _, tc := range []struct{ objective, kind string }{
		{"найди план развития проекта и продолжи последний пункт", "code_editing"},
		{"найди этап разработки проекта и продолжи его выполнять", "code_editing"},
		{"найди дорожную карту, затем заверши следующий этап", "code_editing"},
		{"Find the project roadmap and finish the final milestone", "code_editing"},
		{"найди план развития проекта", string(domain.IntentRepositorySearch)},
		{"show complete project plan", string(domain.IntentRepositorySearch)},
		{"найди план развития проекта и продолжи последний пункт, файлы не меняй", string(domain.IntentRepositorySearch)},
		{"как продолжить разработку проекта?", "text"},
		{"исправь ошибку режима read-only в проекте", "debugging"},
		{"исправь баг, не меняй API", "debugging"},
	} {
		if kind, _ := Intent(tc.objective); kind != tc.kind {
			t.Errorf("%q classified as %s, expected %s", tc.objective, kind, tc.kind)
		}
	}
}

func TestAgentEffortRouting(t *testing.T) {
	caps := domain.Capabilities{Write: true, Filesystem: true, Commands: true}
	var candidates []Candidate
	for _, id := range []string{domain.GPT6Sol, domain.GPT62Sol} {
		candidates = append(candidates, Candidate{Transport: "app-server", Caps: caps, Model: domain.Model{ID: id, Efforts: []string{"low", "medium", "high"}}})
	}
	policy := domain.RoutingPolicy{Policy: "balanced", MaxAutomaticReasoningEffort: "high"}
	for _, tc := range []struct {
		complexity    int
		model, effort string
	}{{1, domain.GPT6Sol, "low"}, {2, domain.GPT6Sol, "medium"}, {3, domain.GPT62Sol, "high"}} {
		got := Select(candidates, policy, "", domain.KindAgentRequest, true, false, 0, tc.complexity, 0)
		if len(got) == 0 || got[0].Model.ID != tc.model || got[0].Effort != tc.effort {
			t.Fatalf("complexity=%d: %+v", tc.complexity, got)
		}
	}
	policy.MaxAutomaticReasoningEffort = "medium"
	got := Select(candidates, policy, "", domain.KindAgentRequest, true, false, 0, 3, 0)
	if len(got) == 0 || got[0].Effort != "medium" {
		t.Fatalf("automatic cap ignored: %+v", got)
	}
}
