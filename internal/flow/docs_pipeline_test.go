package flow

import (
	"slices"
	"strings"
	"testing"
)

func TestDocsSchedule(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pages      []string
		proposed   string
		expected   string
		navigation []string
	}{
		{"single", []string{"README.md"}, "", `[["README.md"]]`, nil},
		{"page and index", []string{"README.md", "docs/api.md"}, "", `[["docs/api.md"]]`, []string{"README.md"}},
		{"default", []string{"a.md", "b.md", "c.md"}, "", `[["a.md","b.md"],["c.md"]]`, nil},
		{"three waves", []string{"a.md", "b.md", "c.md", "d.md", "e.md"}, "", `[["a.md","b.md"],["c.md","d.md"],["e.md"]]`, nil},
		{"by dependency", []string{"README.md", "a.md", "b.md", "c.md"}, `[["b.md","c.md"],["a.md"]]`, `[["b.md","c.md"],["a.md"]]`, []string{"README.md"}},
		{"nested", []string{"README.md", "docs/a.md", "docs/b.mdx", "docs/c.md", "docs/index.mdx"}, `[["docs/c.md"],["docs/a.md"],["docs/b.mdx"]]`, `[["docs/c.md"],["docs/a.md"],["docs/b.mdx"]]`, []string{"README.md", "docs/index.mdx"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config{writePaths: map[string][]string{"code": tc.pages}}
			cfg.enableDocs()
			d := newDocsPipeline(cfg)
			plan := object{}
			if tc.proposed != "" {
				raw, err := strictJSON([]byte(tc.proposed))
				if err != nil {
					t.Fatal(err)
				}
				plan["waves"] = raw
			}
			if err := d.schedule(plan); err != nil {
				t.Fatal(err)
			}
			if got := string(jsonBytes(plan["waves"])); got != tc.expected || !slices.Equal(d.navigation, tc.navigation) {
				t.Fatalf("waves=%s navigation=%v", got, d.navigation)
			}
			if got := string(jsonBytes(d.scope())); !strings.Contains(got, `"max_parallel_writers":2`) || !strings.Contains(got, `"max_waves":3`) {
				t.Fatalf("Лимиты не переданы планировщику: %s", got)
			}
		})
	}
}

func TestDocsPlanRequiresEachPageExactlyOnce(t *testing.T) {
	d := newDocsPipeline(&config{docWaves: 2, docParallel: 1, writePaths: map[string][]string{"code": {"README.md", "a.md", "b.md", "c.md"}}})
	for _, input := range []string{
		`null`, `[]`, `{"a.md":1}`, `["a.md","b.md"]`, `[["a.md","b.md","c.md"]]`,
		`[[],["a.md","b.md","c.md"]]`, `[["a.md"],["b.md"],["c.md"]]`, `[["a.md"],["c.md"]]`,
		`[["a.md","a.md"],["b.md","c.md"]]`, `[["a.md","b.md"],["b.md","c.md"]]`,
		`[["a.md","b.md"],["c.md","README.md"]]`, `[["a.md"],["b.md","./c.md"]]`,
		`[["a.md"],["b.md","../c.md"]]`, `[["a.md"],["b.md","other.md"]]`,
		`[["a.md"],["b.md",false]]`,
	} {
		raw, err := strictJSON([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		if err := d.schedule(object{"waves": raw}); err == nil {
			t.Errorf("Принят неверный план %s", input)
		}
	}
	if err := d.schedule(object{}); err != nil || len(d.waves) != 2 {
		t.Fatalf("План без разбиения не уложился в лимит: %v %v", d.waves, err)
	}
}

func TestDocsPlannerResponseIsIsolated(t *testing.T) {
	raw, err := strictJSON([]byte(`{"status":"ok","steps":["s"],"interfaces":["i"],"acceptance":["a"],"waves":[["one.md"],["two.md"]]}`))
	if err != nil {
		t.Fatal(err)
	}
	original := string(jsonBytes(raw))
	w := &workflow{config: &config{writePaths: map[string][]string{"code": {"one.md", "two.md"}}}}
	validate := func() (roleResult, error) {
		return w.validateRoleResult(step{stage: "plan"}, invocation{}, roleResult{}, raw)
	}
	if _, err := validate(); err == nil {
		t.Fatal("Обычный план принял поле waves")
	}
	w.config.enableDocs()
	parsed, err := validate()
	if err != nil {
		t.Fatal(err)
	}
	d := newDocsPipeline(w.config)
	plan := parsed.parsed.(object)
	if err := d.schedule(plan); err != nil {
		t.Fatal(err)
	}
	if string(jsonBytes(raw)) != original {
		t.Fatal("Расписание изменило сохраненный ответ модели")
	}
	if got := string(jsonBytes(plan)); !strings.Contains(got, `"navigation":[]`) || !strings.Contains(got, `"waves":[["one.md"],["two.md"]]`) {
		t.Fatalf("Ревьюер не увидит расписание: %s", got)
	}
}
