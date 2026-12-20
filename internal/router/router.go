package router

import (
	"regexp"
	"slices"
	"strings"

	"kapell/internal/domain"
)

var sourcePathMention = regexp.MustCompile(`(?:^|[\s\x60"'(])(?:[\w.-]+/)*[\w-]+\.[a-z][a-z0-9_+-]{0,15}(?:$|[\s\x60"'),.?!:])`)

// StandaloneText recognizes literal replies whose input needs no repository context.
func StandaloneText(objective string) bool {
	objective = strings.TrimSpace(strings.ToLower(objective))
	if len(objective) > 256 || strings.ContainsAny(objective, "\n\r") {
		return false
	}
	for _, prefix := range []string{"reply with exactly ", "ответь ровно "} {
		if literal, ok := strings.CutPrefix(objective, prefix); ok {
			return literal != "" && len(strings.Fields(literal)) <= 3
		}
	}
	return false
}

// ProjectReference distinguishes project work from an unrelated conversation.
func ProjectReference(objective string) bool {
	s := strings.ToLower(objective)
	return sourcePathMention.MatchString(s) || containsAny(s, "проект", "репозитори", "кодовую баз", "исходник", "разработ", "дорожную карт", "план развития", "project", "repository", "codebase", "source code", "development", "roadmap")
}

func containsAny(s string, words ...string) bool {
	return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(s, word) })
}

var continuationCommand = regexp.MustCompile(`(?i)(^|[,;.!?:]\s*|(?:^|\s)(?:и|затем|потом|пожалуйста|давай|нужно|надо|необходимо|можешь|можете|and|then|please|can you|could you)\s+)(?:продолжи(?:те)?|продолжай(?:те)?|продолжить|заверши(?:те)?|завершить|доведи(?:те)?|доделай(?:те)?|выполни(?:те)?|выполнить|continue|resume|complete|finish|execute)(?:\s|$|[.!?])`)

// A continuation may refer to a milestone, a plan item, or the project itself.
func ProjectContinuation(objective string) bool {
	s := strings.TrimSpace(strings.ToLower(objective))
	return continuationCommand.MatchString(s) && (ProjectReference(s) || containsAny(s, "план", "пункт", "этап", "задач", "реализац", "работ", "plan", "milestone", "stage", "step", "task", "implementation", "work"))
}

// ExplicitReadOnly protects questions, lookup requests and explicit instructions
// against expanding a read-only task into a write based on model classification.
func ExplicitReadOnly(objective string) bool {
	s := strings.ToLower(strings.TrimSpace(objective))
	if StandaloneText(s) || containsAny(s, "не изменяй файлы", "файлы не изменяй", "не меняй файлы", "файлы не меняй", "ничего не меняй", "ничего не изменяй", "не меняй ничего", "не меняй код", "не изменяй код", "не редактируй файлы", "не правь файлы", "без внесения изменений", "без изменения файлов", "только анализ", "do not edit files", "do not modify files", "don't edit files", "don't change files", "read-only analysis", "read-only review", "only analyze", "without changing files", "no code changes", "do not modify code") || strings.HasSuffix(strings.TrimRight(s, ".!"), "без правок") || strings.HasSuffix(strings.TrimRight(s, ".!"), "без изменений") {
		return true
	}
	if slices.ContainsFunc([]string{"как ", "почему ", "что ", "зачем ", "где ", "what ", "why ", "how ", "where ", "which ", "объясни ", "расскажи ", "explain ", "describe ", "переведи ", "translate ", "summarize ", "резюм", "классифиц", "classify "}, func(prefix string) bool { return strings.HasPrefix(s, prefix) }) {
		return true
	}
	if ProjectContinuation(s) {
		return false
	}
	return slices.ContainsFunc([]string{"найди ", "покажи ", "определи ", "посмотри ", "проанализируй ", "find ", "show ", "locate ", "list ", "inspect ", "analyze "}, func(prefix string) bool { return strings.HasPrefix(s, prefix) }) &&
		!containsAny(s, " и исправ", " и сделай", " и реализ", " и добав", " и измени", " и обнови", " and fix", " and implement", " and change", " and update", " and add")
}

func Classify(objective string) (string, int) {
	s := strings.ToLower(objective)
	rules := []struct {
		kind  string
		words []string
	}{
		{"architecture", []string{"architecture", "архитектур"}},
		{"debugging", []string{"debug", "fix", "ошиб", "исправ"}},
		{"code_review", []string{"review", "ревью"}},
		{"documentation", []string{"document", "readme", "документац"}},
		{"research", []string{"research", "исслед"}},
		{"summarization", []string{"summar", "резюм"}},
		{"testing", []string{"test", "тест"}},
		{"classification", []string{"classif", "классифиц"}},
		{"planning", []string{"plan", "спланир"}},
		{"code_generation", []string{"implement", "create", "реализ", "добав"}},
	}
	kind := "code_editing"
	for _, rule := range rules {
		if slices.ContainsFunc(rule.words, func(word string) bool { return strings.Contains(s, word) }) {
			kind = rule.kind
			break
		}
	}
	complexity := 1
	if len(s) > 400 || kind == "debugging" || kind == "research" {
		complexity = 2
	}
	if len(s) > 1600 || kind == "architecture" {
		complexity = 3
	}
	return kind, complexity
}

func Kind(role, task string) string {
	switch role {
	case "analyst":
		if task == string(domain.IntentRepositorySearch) {
			return "text"
		}
		return task
	case "classifier":
		return "classification"
	case "planner":
		if task == "architecture" || task == "research" {
			return task
		}
		return "planning"
	case "reviewer":
		return "code_review"
	case "summarizer":
		return "summarization"
	case "fixer":
		return "debugging"
	default:
		return task
	}
}

type Candidate struct {
	policyOrder     int
	premiumFallback bool
	Effort          string
	Transport       string
	Reservation     int64
	Name            string
	Caps            domain.Capabilities
	Model           domain.Model
	Score           int64
}

// EvidenceScore discounts sparse outcomes and caps the influence of observed usage.
func EvidenceScore(success, failure, tokens int64) int64 {
	if success+failure == 0 {
		return -25
	}
	return 100*(success-failure)/(success+failure+4) - min(20, tokens/1000)
}

func Rank(items []Candidate, kind string, writing, parallel bool, contextBytes, complexity int) []Candidate {
	var filtered []Candidate
	for _, c := range items {
		if (writing && (!c.Caps.Write || !c.Caps.Filesystem || !c.Caps.Commands)) || (parallel && c.Caps.Manual) {
			continue
		}
		if len(c.Model.Kinds) > 0 && !slices.Contains(c.Model.Kinds, kind) {
			continue
		}
		if c.Model.Context > 0 && contextBytes > c.Model.Context {
			continue
		}
		c.Score += int64(c.Model.Quality*complexity*100) - min(40, c.Model.LatencyMS/500)
		filtered = append(filtered, c)
	}
	localText := func(c Candidate) bool {
		return !c.Caps.Filesystem && !c.Caps.Paid && !c.Caps.Manual && !c.Caps.TestOnly
	}
	slices.SortFunc(filtered, func(a, b Candidate) int {
		if a.premiumFallback != b.premiumFallback {
			if a.premiumFallback {
				return 1
			}
			return -1
		}
		if !writing && complexity <= 2 && (a.Transport == "responses") != (b.Transport == "responses") {
			if a.Transport == "responses" {
				return -1
			}
			return 1
		}
		if kind == "summarization" && localText(a) != localText(b) {
			if localText(a) {
				return -1
			}
			return 1
		}
		if a.Caps.Tier != b.Caps.Tier {
			return a.Caps.Tier - b.Caps.Tier
		}
		if a.Caps.Paid && a.Reservation != b.Reservation {
			if a.Reservation < b.Reservation {
				return -1
			}
			return 1
		}
		if a.policyOrder != b.policyOrder {
			return a.policyOrder - b.policyOrder
		}
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		if a.Name == b.Name {
			if a.Model.CatalogOrder != b.Model.CatalogOrder {
				return a.Model.CatalogOrder - b.Model.CatalogOrder
			}
			return strings.Compare(a.Model.ID, b.Model.ID)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return filtered
}

// Intent uses local rules so a text answer or small edit needs no routing inference.
func Intent(objective string) (string, int) {
	s := strings.ToLower(strings.TrimSpace(objective))
	kind, complexity := Classify(objective)
	if StandaloneText(s) {
		return "text", 1
	}
	prefix := s
	if command, _, ok := strings.Cut(s, ":"); ok {
		prefix = strings.TrimSpace(command) + " "
	}
	for _, command := range []struct{ prefix, kind string }{
		{"classify ", "classification"}, {"categorize ", "classification"}, {"классифиц", "classification"},
		{"summarize ", "summarization"}, {"summarise ", "summarization"}, {"резюм", "summarization"}, {"суммариз", "summarization"},
		{"translate ", "text"}, {"переведи ", "text"},
	} {
		if strings.HasPrefix(s, command.prefix) || prefix == command.prefix {
			return command.kind, complexity
		}
	}
	has := func(words ...string) bool {
		return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(s, word) })
	}
	write := has("implement", "add ", "fix ", "adjust ", "edit ", "modify ", "replace ", "change ", "refactor", "create ", "rename ", "remove ", "update ", "delete ", "rewrite ", "переимен", "удали", "обнови", "рефактор", "сделай", "реализ", "добав", "исправ", "замени", "измени", "перепиши", "создай") || ProjectContinuation(s)
	if ExplicitReadOnly(s) {
		write = false
	}
	if slices.ContainsFunc([]string{"how ", "why ", "what is ", "explain ", "как ", "почему ", "объясни ", "расскажи "},
		func(prefix string) bool { return strings.HasPrefix(s, prefix) }) {
		if has("repo", "codebase", "репозитори", "проекте", "the project", "this project", "our project", "этого проекта", "текущего проекта") || sourcePathMention.MatchString(s) {
			return "architecture", 2
		}
		return "text", 1
	}
	if write && has("compile error", "compilation", "does not compile", "doesn't compile", "failed tests", "tests are failing", "компиляц", "не компилиру", "тесты падают") {
		return "compilation", 2
	}
	if has("architecture", "архитектур") && (!write || strings.HasSuffix(s, "?")) {
		return "architecture", 3
	}
	if has("review ", "ревью") && !write {
		return "code_review", 2
	}
	if !write && (kind == "classification" || kind == "summarization") {
		return kind, complexity
	}
	if !write && (strings.HasSuffix(s, "?") || has("explain ", "what is ", "tell me", "объясни", "расскажи", "ответь")) {
		if has("repo", "codebase", "репозитори", "проекте", "the project", "this project", "our project", "этого проекта", "текущего проекта") || sourcePathMention.MatchString(s) {
			return "architecture", 2
		}
		return "text", 1
	}
	if write && (complexity == 3 || len(s) > 400 || has("multi-file", "migration", "concurren", "многофайлов", "миграци", "конкурент")) {
		return "code_generation", 3
	}
	if write && (kind == "architecture" || kind == "code_review" || kind == "planning") {
		return "code_editing", 2
	}
	if !write {
		if has("найди", "определи", "покажи", "find ", "locate ", "show ") && (ProjectReference(s) || has("этап разработки", "development stage", "project milestone", "текущий этап")) {
			return string(domain.IntentRepositorySearch), 1
		}
		switch kind {
		case "research", "planning", "architecture", "code_review":
			return kind, complexity
		default:
			return "text", 1
		}
	}
	return kind, complexity
}
