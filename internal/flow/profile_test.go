package flow

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sdlc-flow/configs"
)

func profileFixture(t *testing.T) (string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	t.Setenv("SDLC_CONFIG", "")
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	return root, repo
}

func profileOutput(t *testing.T, want int, args ...string) []byte {
	t.Helper()
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "output")
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.CreateTemp(dir, "error")
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, log
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	code := profileCLI(args)
	if err := errors.Join(f.Close(), log.Close()); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(f.Name())
	if err != nil || code != want || code != 0 && len(out) > 0 {
		t.Fatalf("%v returned %d, stdout %q, read error %v", args, code, out, err)
	}
	message, err := os.ReadFile(log.Name())
	if err != nil || (len(message) == 0) != (code == 0) {
		t.Fatalf("%v returned %d, stderr %q, read error %v", args, code, message, err)
	}
	if code != 0 {
		return message
	}
	return out
}

func TestEmbeddedStartProfile(t *testing.T) {
	root, repo := profileFixture(t)
	if err := os.WriteFile(filepath.Join(repo, "config.json"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	path, data, c, err := loadStartProfile(repo, "")
	if err != nil || path != "" || !bytes.Equal(data, profileOutput(t, 0, "config")) {
		t.Fatalf("embedded profile %q: %v", path, err)
	}
	if !bytes.Equal(jsonBytes(c.raw["documentation"]), jsonBytes(object{"max_waves": 3, "max_parallel_writers": 2})) {
		t.Fatal("во встроенном профиле должны быть указаны лимиты волн и авторов")
	}
	if c.subscriptionRoutes || c.raw["route_policy"] != nil || c.formatCorrection != "direct" || !c.allowSingleWriter ||
		c.automatic == nil || !slices.Equal(c.automatic.roots, []string{"."}) || c.timeout != 300*time.Second ||
		c.questionTimeout != c.timeout || c.fileLimit != 64 || c.inputLimit != 2<<20 || c.outputLimit != 8<<20 ||
		c.planRetries != 1 || c.repairRetries != 2 || !c.tiered() {
		t.Fatal("wrong built-in policy")
	}
	for _, role := range tieredRoles {
		want := goDeepSeekHigh
		switch role {
		case "plan_review":
			want = modelRoute{astraProvider, "gpt-6.2-sol", "high"}
		case "review":
			want = astra63
		case "extra_review":
			want = modelRoute{claudeProvider, "claude-opus-5-6", "high"}
		}
		if got := c.routesFor(role); len(got) != 2 || got[0] != want {
			t.Fatalf("wrong built-in role %s: %v", role, got)
		}
	}
	if len(c.checks) != 1 || !c.checks[0].structural() || len(c.checks[0].red) != 1 || !c.checks[0].red[1] {
		t.Fatal("expected only the structural check")
	}
	w := workflow{ctx: t.Context(), config: c}
	if issue, err := w.preflightChecks(root); err != nil || issue != "" {
		t.Fatalf("built-in preflight %q: %v", issue, err)
	}
	if got := profileOutput(t, 0, "config", "--resolve", repo); !bytes.Equal(got, jsonLine(object{"path": nil, "defaults": c.raw})) {
		t.Fatalf("invalid built-in resolution %s", got)
	}
	profileOutput(t, 3, "config", "--resolve", ".")
	profileOutput(t, 3, "config", "--resolve", filepath.Join(repo, "config.json"))
	if _, err := os.Stat(filepath.Join(root, "xdg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reading defaults created a directory")
	}
}

func TestClaudeReviewEfforts(t *testing.T) {
	c := config{routeMatrix: tieredMatrix}
	for _, effort := range []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"} {
		route := modelRoute{claudeProvider, "claude-opus-5-6", effort}
		_, err := c.parseRoute(route.selection(), "extra_review")
		if (err != nil) != (effort == "off" || effort == "minimal") {
			t.Errorf("effort %s: %v", effort, err)
		}
	}
}

func TestEffectiveTierOnlyRaisesRisk(t *testing.T) {
	for _, tc := range []struct {
		declared, want string
		files          []string
	}{
		{"S", "S", []string{"src/slug.py", "tests/test_slug.py"}},
		{"S", "M", []string{"a", "b", "c"}},
		{"S", "M", []string{"pkg/API/handlers.go"}},
		{"S", "M", []string{"pkg/APIHandler.go"}},
		{"S", "L", []string{"pkg/loginHandler.go"}},
		{"S", "L", []string{"pkg/userSession.go"}},
		{"S", "M", []string{"package.json"}},
		{"S", "M", []string{"configs/defaults.json"}},
		{"S", "M", []string{"app/userSettings.ts"}},
		{"S", "L", []string{"src/userAuth.ts"}},
		{"S", "S", []string{"src/author.ts"}},
		{"S", "M", []string{"user_settings.go"}},
		{"M", "M", []string{"a", "b", "c", "d", "e", "f"}},
		{"M", "L", []string{"a", "b", "c", "d", "e", "f", "g"}},
		{"S", "L", []string{"db/migrations/change.sql"}},
		{"M", "L", []string{"src/permissions.ts"}},
		{"S", "L", []string{"infra/main.tf"}},
		{"L", "L", []string{"simple.py"}},
	} {
		if got := effectiveTier(tc.declared, tc.files); got != tc.want {
			t.Errorf("%s %v: got %s, want %s", tc.declared, tc.files, got, tc.want)
		}
	}
}

func TestTieredReviewerCanReuseWriterAfterFallback(t *testing.T) {
	alias := modelRoute{ccProvider, strings.ToUpper(ccDeepSeek.model), "high"}
	cfg := &config{routeMatrix: tieredMatrix, roles: map[string]object{
		"code": goDeepSeekHigh.selection(), "tests": goDeepSeekHigh.selection(),
		"review": astra63.selection(), "extra_review": sol62.selection(),
	}, fallbacks: map[string]modelRoute{"review": alias, "extra_review": alias}}
	var state routeState
	for _, role := range writers {
		if !cfg.routeAllowed(role, goDeepSeekHigh) {
			t.Fatalf("writer %s route is not allowed", role)
		}
		state.remember(role, goDeepSeekHigh.physical())
	}
	for _, role := range []string{"review", "extra_review"} {
		if !slices.Contains(cfg.routesFor(role), alias) || !cfg.routeAllowed(role, alias) {
			t.Fatalf("reviewer %s fallback route is not allowed", role)
		}
		state.remember(role, alias.physical())
		if alias.physical() != goDeepSeekHigh.physical() || !state.used[role][goDeepSeekHigh.physical()] {
			t.Fatalf("reviewer %s did not remember the shared model", role)
		}
	}
	if !(&routeState{}).restore(cfg, object{
		"code": []any{goDeepSeekHigh.physical()}, "tests": []any{goDeepSeekHigh.physical()},
		"review": []any{goDeepSeekHigh.physical()}, "extra_review": []any{goDeepSeekHigh.physical()},
	}) {
		t.Fatal("restore blocked shared fallback model")
	}
}

func TestProfileCLIAndPriority(t *testing.T) {
	root, repo := profileFixture(t)
	xdg := filepath.Join(root, "xdg", "sdlc", "config.json")
	profileOutput(t, 0, "init", "--help")
	profileOutput(t, 3, "init", "--config=")
	if linuxPatchOnly {
		if msg := profileOutput(t, 3, "init"); !strings.Contains(string(msg), "sdlc config") {
			t.Fatalf("init hint on Linux: %q", msg)
		}
		if _, err := os.Stat(xdg); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("init wrote a profile on Linux")
		}
		if err := os.MkdirAll(filepath.Dir(xdg), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(xdg, []byte(configs.DefaultProfile), 0600); err != nil {
			t.Fatal(err)
		}
	} else {
		profileOutput(t, 0, "init")
		if info, err := os.Stat(xdg); err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("invalid initialized file: %v, %v", info, err)
		}
		if data, err := os.ReadFile(xdg); err != nil || !bytes.Equal(data, profileOutput(t, 0, "config")) {
			t.Fatal("профиль из init отличается от вывода config", err)
		}
	}
	if got := profileOutput(t, 0, "config", "--resolve", repo); !bytes.Equal(got, jsonLine(object{"path": xdg})) {
		t.Fatalf("external resolution printed more than the path: %q", got)
	}
	env, explicit := filepath.Join(root, "env.json"), filepath.Join(root, "explicit.json")
	t.Setenv("SDLC_CONFIG", env)
	profileOutput(t, 3, "config", "--resolve", repo)
	if linuxPatchOnly {
		for _, path := range []string{env, explicit} {
			if err := os.WriteFile(path, []byte(configs.DefaultProfile), 0600); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		profileOutput(t, 0, "init", "--config", env)
		profileOutput(t, 0, "init", "--config=explicit.json")
	}
	for arg, want := range map[string]string{"": env, "explicit.json": explicit} {
		path, data, _, err := loadStartProfile(repo, arg)
		if err != nil || path != want || string(data) != configs.DefaultProfile {
			t.Fatalf("load %q returned %q, %v", arg, path, err)
		}
	}
	if err := os.WriteFile(env, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	profileOutput(t, 3, "config", "--resolve", repo)
	if !linuxPatchOnly {
		profileOutput(t, 3, "init")
		if data, err := os.ReadFile(env); err != nil || string(data) != "broken" {
			t.Fatal("init overwrote the existing profile")
		}
	}
	if _, _, _, err := loadStartProfile(repo, explicit); err != nil {
		t.Fatalf("explicit profile must win over invalid SDLC_CONFIG: %v", err)
	}
	t.Setenv("SDLC_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	home := filepath.Join(root, "home", ".config", "sdlc", "config.json")
	if linuxPatchOnly {
		if err := os.MkdirAll(filepath.Dir(home), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(home, []byte(configs.DefaultProfile), 0600); err != nil {
			t.Fatal(err)
		}
		if msg := profileMessage(os.ErrNotExist); strings.Contains(msg, "sdlc init") || !strings.Contains(msg, "config") {
			t.Fatalf("missing profile hint on Linux: %q", msg)
		}
	} else {
		profileOutput(t, 0, "init")
	}
	path, _, _, err := loadStartProfile(repo, "")
	if err != nil || path != home {
		t.Fatalf("home profile %q: %v", path, err)
	}
}

func TestStartProfileFailsClosed(t *testing.T) {
	root, repo := profileFixture(t)
	write := func(name, contents string) string {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	reject := func(path string) {
		t.Helper()
		if _, data, c, err := loadStartProfile(repo, path); err == nil || c != nil || data != nil {
			t.Fatalf("accepted unsafe or invalid profile %q", path)
		}
	}
	reject("missing.json")
	reject(root)
	reject(write("short.json", `{"allow_single_writer":true}`))
	reject(write("duplicate.json", strings.Replace(configs.DefaultProfile, `"timeout":`, `"timeout": 1, "timeout":`, 1)))
	reject(write("large.json", configs.DefaultProfile+strings.Repeat(" ", profileLimit)))
	inside := write("repo/inside.json", configs.DefaultProfile)
	reject(inside)
	if err := os.Symlink(repo, "alias"); err != nil {
		t.Fatal(err)
	}
	reject("alias/inside.json")
	outside := write("outside.json", configs.DefaultProfile)
	reject("missing/../outside.json")
	if err := os.Symlink(outside, "link.json"); err != nil {
		t.Fatal(err)
	}
	reject("link.json")
	profileOutput(t, 3, "init", "--config=link.json")
	if err := os.Chmod(outside, 0664); err != nil {
		t.Fatal(err)
	}
	reject(outside)
	if err := os.Link(inside, "hardlink.json"); err != nil {
		t.Fatal(err)
	}
	reject("hardlink.json")
	if err := os.MkdirAll("xdg/sdlc", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.json", "xdg/sdlc/config.json"); err != nil {
		t.Fatal(err)
	}
	reject("")
}

func TestStartProfileStrictPathsAndSafeDiagnostics(t *testing.T) {
	root, repo := profileFixture(t)
	name := filepath.Join(root, "profile.json")
	t.Setenv("SDLC_CONFIG", name)
	for _, field := range []string{
		`"input_paths":null`, `"input_paths":["hidden","hidden"]`, `"input_paths":[false]`,
		`"write_paths":[]`, `"write_paths":{"code":["hidden"]}`,
		`"write_paths":{"code":"hidden","tests":[]}`, `"write_paths":{"code":["../hidden"],"tests":[]}`,
		`"write_paths":{"code":["hidden"],"tests":["HIDDEN"]}`, `"write_paths":{"code":[],"tests":[]}`,
	} {
		data := strings.Replace(configs.DefaultProfile, "{", "{"+field+",", 1)
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := preparationConfig(name, repo); err != nil {
			t.Fatalf("changed manual prepare for %s: %v", field, err)
		}
		if _, _, _, err := loadStartProfile(repo, ""); err == nil {
			t.Fatalf("accepted %s", field)
		}
		msg := string(profileOutput(t, 3, "config", "--resolve", repo))
		if strings.Contains(msg, "hidden") || !strings.Contains(msg, "write_paths") {
			t.Fatalf("unexpected path diagnostic: %q", msg)
		}
	}
	bad := strings.Replace(configs.DefaultProfile, `"files": 64`, `"files": "hidden"`, 1)
	if err := os.WriteFile(name, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	msg := string(profileOutput(t, 3, "config", "--resolve", repo))
	if strings.Contains(msg, "hidden") || !strings.Contains(msg, "limits") || !strings.Contains(msg, "целые") {
		t.Fatalf("unexpected limit diagnostic: %q", msg)
	}
}

func TestProfileOptionsAndModelSharing(t *testing.T) {
	value, err := strictJSON([]byte(configs.DefaultProfile))
	if err != nil {
		t.Fatal(err)
	}
	raw := value.(object)
	delete(raw, "format_correction")
	delete(raw, "allow_single_writer")
	delete(raw, "documentation")
	delete(raw, "automatic")
	c, err := parseProfile(raw, true)
	if err != nil || c.formatCorrection != "advisor" || c.allowSingleWriter || c.automatic != nil {
		t.Fatalf("changed legacy defaults: %v", err)
	}
	for _, mode := range []string{"advisor", "direct", "off"} {
		c, err := parseProfile(merge(raw, object{"format_correction": mode}), true)
		if err != nil || c.formatCorrection != mode {
			t.Fatalf("invalid mode %q: %v", mode, err)
		}
	}
	for _, invalid := range []object{
		{"format_correction": nil}, {"format_correction": true}, {"format_correction": "never"},
		{"allow_single_writer": nil}, {"allow_single_writer": "true"}, {"allow_single_writer": 1},
	} {
		if _, err := parseProfile(merge(raw, invalid), true); err == nil {
			t.Fatalf("accepted %v", invalid)
		}
	}
	profiles := raw["roles"].(object)
	for _, role := range []string{"plan", "plan_review", "code", "tests", "review", "extra_review"} {
		profiles[role] = goDeepSeekHigh.selection()
	}
	shared, err := parseProfile(raw, true)
	if err != nil {
		t.Fatal(err)
	}
	var state routeState
	if !state.restore(shared, object{
		"plan": []any{goDeepSeekHigh.model}, "plan_review": []any{goDeepSeekHigh.model},
		"code": []any{goDeepSeekHigh.model}, "tests": []any{goDeepSeekHigh.model},
		"review": []any{goDeepSeekHigh.model}, "extra_review": []any{goDeepSeekHigh.model},
	}) {
		t.Fatal("failed to restore a shared tiered model")
	}
	profiles["plan"], profiles["plan_review"] = ccDeepSeek.selection(), goDeepSeekHigh.selection()
	if _, err := parseProfile(raw, true); err != nil {
		t.Fatalf("rejected a plan reviewed by the same physical model under an alias: %v", err)
	}
	// В прежних профилях роли авторов и обоих ревьюеров можно совмещать.
	delete(raw, "fallbacks")
	delete(profiles, "extra_review")
	for _, role := range []string{"code", "tests", "mini_review", "review"} {
		profiles[role] = goDeepSeekHigh.selection()
	}
	if _, err := parseProfile(raw, true); err != nil {
		t.Fatalf("rejected one model for both authors and both reviewers: %v", err)
	}
	profiles["plan"], profiles["plan_review"] = goGLM.selection(), goGLM.selection()
	if _, err := parseProfile(raw, true); err != nil {
		t.Fatalf("rejected the same model for plan and plan_review: %v", err)
	}
	profiles["plan"], profiles["plan_review"] = ccGLM.selection(), goGLM.selection()
	if _, err := parseProfile(raw, true); err != nil {
		t.Fatalf("rejected a plan reviewed by the same physical model: %v", err)
	}
	for _, matrix := range []string{subscriptionMatrix, subscriptionMatrixV2} {
		for _, role := range roles {
			route := originalSubscriptionRoles[role]
			if matrix == subscriptionMatrixV2 {
				route = subscriptionV2Routes[role][0]
			}
			profiles[role] = route.selection()
		}
		policy := object{"matrix": matrix, "usage_credits_disabled": true}
		c, err := parseProfile(merge(raw, object{"route_policy": policy}), true)
		if err != nil || c.routeMatrix != matrix {
			t.Fatalf("rejected %s: %v", matrix, err)
		}
	}
	if _, err := parseProfile(raw, true); err != nil {
		t.Fatalf("rejected matching tests and mini_review models outside the route matrix: %v", err)
	}
}

func profileWithDocumentation(t *testing.T, options string) object {
	t.Helper()
	value, err := strictJSON([]byte(configs.DefaultProfile))
	if err != nil {
		t.Fatal(err)
	}
	raw := value.(object)
	if options == "" {
		delete(raw, "documentation")
	} else if raw["documentation"], err = strictJSON([]byte(options)); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestProfileDocumentationLimits(t *testing.T) {
	for _, tc := range []struct {
		options         string
		waves, parallel int
	}{
		{"", 3, 2},
		{`{}`, 3, 2},
		{`{"max_waves":2}`, 2, 2},
		{`{"max_parallel_writers":1}`, 3, 1},
		{`{"max_waves":3,"max_parallel_writers":5}`, 3, 5},
	} {
		profile := profileWithDocumentation(t, tc.options)
		for _, auto := range []bool{true, false} {
			raw := merge(profile)
			if !auto {
				raw["input_paths"] = []any{}
				raw["write_paths"] = object{"code": []any{"app.go"}, "tests": []any{"app_test.go"}}
			}
			before := jsonBytes(raw)
			c, err := parseProfile(raw, auto)
			if err != nil || c.docs || c.docWaves != tc.waves || c.docParallel != tc.parallel {
				t.Fatal(tc, auto, err)
			}
			c.enableDocs()
			if c.docWaves != tc.waves || c.docParallel != tc.parallel || !bytes.Equal(before, jsonBytes(c.raw)) {
				t.Fatal("режим документации изменил профиль или его лимиты", tc)
			}
		}
	}
	var c config
	c.enableDocs()
	if c.docWaves != 3 || c.docParallel != 2 {
		t.Fatal("без профиля нужны до трех волн и до двух авторов одновременно")
	}
}

func TestProfileDocumentationRejectsInvalidLimits(t *testing.T) {
	root, repo := profileFixture(t)
	name := filepath.Join(root, "profile.json")
	t.Setenv("SDLC_CONFIG", name)
	for _, tc := range []struct{ value, hint string }{
		{"null", "объект"}, {"[]", "объект"}, {`{"private":1}`, "объект"},
		{`{"max_waves":1}`, "max_waves"}, {`{"max_waves":4}`, "max_waves"},
		{`{"max_waves":2.5}`, "max_waves"}, {`{"max_waves":"private"}`, "max_waves"},
		{`{"max_parallel_writers":0}`, "max_parallel_writers"}, {`{"max_parallel_writers":6}`, "max_parallel_writers"},
		{`{"max_parallel_writers":null}`, "max_parallel_writers"}, {`{"max_parallel_writers":true}`, "max_parallel_writers"},
	} {
		data := jsonLine(profileWithDocumentation(t, tc.value))
		if err := os.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
		msg := string(profileOutput(t, 3, "config", "--resolve", repo))
		if !strings.Contains(msg, "documentation") || !strings.Contains(msg, tc.hint) || strings.Contains(msg, "private") {
			t.Fatal(tc.value, msg)
		}
	}
}

func TestProfileCheckValidation(t *testing.T) {
	parse := func(src string) ([]check, error) {
		t.Helper()
		obj, err := strictJSON([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		return parseChecks([]any{obj})
	}
	for _, src := range []string{
		`{"argv":["tool"],"red_exit_codes":[1],"old_code":true}`,
		`{"argv":["tool"],"red_exit_codes":[1],"old_code":true,"probeArgv":["tool"],"fixtureId":"empty","probeExitCode":0}`,
		`{"argv":["tool"],"red_exit_codes":[],"probeArgv":["tool"],"fixtureId":"empty","probeExitCode":0}`,
		`{"argv":["sdlc","structure"],"red_exit_codes":[1],"old_code":false}`,
	} {
		checks, err := parse(src)
		if err != nil || checks[0].oldCode != strings.Contains(src, `"old_code":true`) || (checks[0].probe != nil) != strings.Contains(src, "probeArgv") {
			t.Fatalf("unexpected parsing of %s: %v", src, err)
		}
	}
	for _, src := range []string{
		`{"argv":["tool"],"red_exit_codes":[],"old_code":true}`,
		`{"argv":["tool"],"red_exit_codes":[1],"old_code":"true"}`,
		`{"argv":["tool"],"red_exit_codes":[1],"old_code":null}`,
		`{"argv":["tool"],"red_exit_codes":[1],"old_code":false,"fixtureId":null}`,
		`{"argv":["tool"],"red_exit_codes":[1],"old_code":true,"probeArgv":["tool"],"fixtureId":"empty"}`,
		`{"argv":["tool"],"red_exit_codes":[1],"probeArgv":["sdlc","structure"],"fixtureId":"empty","probeExitCode":0}`,
		`{"argv":["sdlc","structure"],"red_exit_codes":[1],"old_code":true}`,
		`{"argv":["sdlc","structure"],"red_exit_codes":[1],"probeArgv":["tool"],"fixtureId":"empty","probeExitCode":0}`,
		`{"argv":["sdlc","structure","extra"],"red_exit_codes":[1]}`,
		`{"argv":["/usr/bin/sdlc","structure"],"red_exit_codes":[1]}`,
	} {
		if _, err := parse(src); err == nil {
			t.Fatalf("accepted %s", src)
		}
	}
	w := workflow{ctx: t.Context()}
	for _, entry := range []check{
		{argv: []string{"sdlc", "structure"}, probe: &checkProbe{}},
		{argv: []string{"sdlc", "structure"}, oldCode: true},
		{argv: []string{"sdlc", "structure", "extra"}},
	} {
		if issue, err := w.probeCheck(t.TempDir(), 0, entry); err != nil || issue != "incompatible" {
			t.Fatalf("invalid built-in preflight %q: %v", issue, err)
		}
	}
}

func TestStructureSnapshot(t *testing.T) {
	for _, tc := range []struct{ file, text, failure string }{
		{"src/main.go", "package main\nfunc main() {}\n", ""},
		{"run.sh", "#!/bin/sh\nexit 17\n", ""},
		{"docs.md", "Example\n=======\ntext <<<<<<< HEAD\n=======\n>>>>>>> topic\n", ""},
		{"example.py", "print('<<<<<<< HEAD')\nprint('=======')\nprint('>>>>>>> topic')", ""},
		{"tsconfig.app.json", "{// comment\n\"files\": [],\n}", ""},
		{".vscode/settings.json", "{ /* comment */ }", ""},
		{"data.json", `{"ok":true}`, ""},
		{"data.json", `{"hidden":1,"hidden":2}`, "invalid JSON"},
		{"data.json", `{"hidden":1} []`, "invalid JSON"},
		{"data.json", `{"hidden":1,}`, "invalid JSON"},
		{"src/main.go", "package main\n//line hidden:1000\nfunc hidden( {", "Go syntax at line 3"},
		{"main.rs", "text\r\n<<<<<<< HEAD\r\nhidden\r\n||||||| base\r\n=======\r\n>>>>>>> branch", "conflict markers at line 2"},
		{"data", "hidden\x00", "NUL"},
		{"data", "hidden\xff", "UTF-8"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "tree")
			if err := materialize(dir, sourceFiles{tc.file: {mode: 0755, data: []byte(tc.text)}}); err != nil {
				t.Fatal(err)
			}
			result, err := checkStructure(t.Context(), dir)
			output := string(result.stdout) + string(result.stderr)
			if err != nil || len(output) > 1024 || strings.Contains(output, "hidden") {
				t.Fatalf("unsafe result %q, err %v", output, err)
			}
			if tc.failure == "" {
				if result.code != 0 || !strings.Contains(output, "No project tests") {
					t.Fatalf("unexpected failure %q", output)
				}
			} else if result.code != 1 || !strings.Contains(output, tc.failure) || !strings.Contains(output, tc.file) {
				t.Fatalf("expected %q in %q", tc.failure, output)
			}
		})
	}
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := checkStructure(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := checkStructure(t.Context(), dir); err == nil {
		t.Fatal("accepted a symlink")
	}
}
