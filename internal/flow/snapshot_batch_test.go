package flow

import (
	"errors"
	"math"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSnapshotBatch(t *testing.T) {
	a, b, cached := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	first, second := a+" blob 2\n", b+" blob 1\n"
	headers, body := first+second, first+"a\n\n"+second+"b\n"
	fixture := func(t *testing.T, replies ...string) *headTree {
		t.Helper()
		w := workflow{ctx: t.Context(), repo: t.TempDir(), config: &config{
			inputPaths: []string{"a", "cached", "copy", "b"}, writePaths: map[string][]string{"code": {"new"}},
			inputLimit: 6, outputLimit: 2, timeout: 5 * time.Second,
		}}
		tree := w.openHeadTree("head")
		tree.trees[tree.head] = map[string][]treeEntry{
			"a": {{"a", "100644", a}}, "copy": {{"copy", "100755", a}},
			"b": {{"b", "100644", b}}, "cached": {{"cached", "100644", cached}},
		}
		tree.blobs[cached] = sourceFile{data: []byte("c")}
		original := startProcess
		calls := 0
		t.Cleanup(func() {
			startProcess = original
			if calls != len(replies) {
				t.Errorf("got %d Git calls, want %d", calls, len(replies))
			}
		})
		startProcess = func(cmd *exec.Cmd) error {
			if calls >= len(replies) || !slices.Equal(cmd.Args, gitArgs("cat-file", []string{"--batch-check", "--batch"}[calls])) {
				t.Fatalf("unexpected command: %v", cmd.Args)
			}
			cmd.Path = "/bin/sh"
			cmd.Args = []string{cmd.Path, "-c", `[ "$(cat; printf .)" = "$1." ] && printf '%s' "$2"`, "fixture", a + "\n" + b + "\n", replies[calls]}
			calls++
			return cmd.Start()
		}
		return tree
	}

	t.Run("explorer reads only unseen paths in request order", func(t *testing.T) {
		tree := fixture(t, headers, body)
		tree.w.config.automatic = &automaticPolicy{fileBytes: 2}
		tree.w.config.fileLimit = 4
		paths := []string{"copy", "cached", "b", "a"}
		remaining := 5
		seen := stringSet{"cached": true}
		files, err := tree.readContext(paths, pathSet(paths), seen, &remaining)
		if err != nil || remaining != 0 || len(seen) != 4 ||
			string(jsonBytes(files)) != `[{"path":"copy","text":"a\n"},{"path":"b","text":"b"},{"path":"a","text":"a\n"}]` {
			t.Fatalf("read: %v, remaining=%d, %v", files, remaining, err)
		}
		if _, err := tree.snapshot(); err != nil {
			t.Fatal("snapshot must reuse the explorer cache", err)
		}
	})
	for _, tc := range []struct {
		name               string
		remaining, perFile int
	}{
		{"explorer remaining bytes", 5, 2},
		{"explorer per file", 6, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := fixture(t, headers)
			tree.w.config.automatic = &automaticPolicy{fileBytes: tc.perFile}
			paths := tree.w.config.inputPaths
			tree.w.config.fileLimit = len(paths)
			if _, err := tree.readContext(paths, pathSet(paths), stringSet{}, &tc.remaining); !errors.Is(err, errSnapshotLimit) {
				t.Fatal("explorer limit", err)
			}
		})
	}
	t.Run("explorer checks permissions before reading", func(t *testing.T) {
		tree := fixture(t)
		tree.w.config.automatic = &automaticPolicy{fileBytes: 2}
		tree.w.config.fileLimit = 4
		remaining := 6
		if _, err := tree.readContext([]string{"a", "b", "copy"}, pathSet([]string{"a", "b"}), stringSet{}, &remaining); err == nil {
			t.Fatal("read outside the permitted paths")
		}
	})
	t.Run("modes and cache", func(t *testing.T) {
		tree := fixture(t, headers, body)
		files, err := tree.snapshot()
		if err != nil || len(files) != 4 || files["a"].mode != 0644 || files["copy"].mode != 0755 ||
			string(files["a"].data) != "a\n" || string(files["copy"].data) != "a\n" ||
			string(files["b"].data) != "b" || string(files["cached"].data) != "c" {
			t.Fatalf("snapshot: %v %v", files, err)
		}
		tree.w.config.writePaths["tests"] = []string{"other"}
		tree.trees[tree.head]["other"] = []treeEntry{{"other", "100644", a}}
		if _, err := tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
			t.Fatalf("unlisted write target: %v", err)
		}
	})
	t.Run("large limits and empty blob", func(t *testing.T) {
		empty := b + " blob 0\n"
		tree := fixture(t, first+empty, first+"a\n\n"+empty+"\n")
		tree.w.config.inputLimit, tree.w.config.outputLimit = math.MaxInt, math.MaxInt
		files, err := tree.snapshot()
		if err != nil || len(files) != 4 || len(files["b"].data) != 0 {
			t.Fatalf("snapshot: %v %v", files, err)
		}
	})
	for _, tc := range []struct {
		name          string
		input, output int
		check         string
	}{
		{"duplicate and cached bytes", 5, 2, headers},
		{"per file", 6, 1, headers},
		{"repeated size overflow", math.MaxInt, math.MaxInt, a + " blob " + strconv.Itoa(math.MaxInt) + "\n" + second},
		{"frame overflow", math.MaxInt, math.MaxInt, first + b + " blob " + strconv.Itoa(math.MaxInt-5) + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := fixture(t, tc.check)
			tree.w.config.inputLimit, tree.w.config.outputLimit = tc.input, tc.output
			if _, err := tree.snapshot(); !errors.Is(err, errSnapshotLimit) {
				t.Fatalf("limit: %v", err)
			}
		})
	}
	for name, replies := range map[string][]string{
		"wrong oid": {second + first}, "wrong type": {first + b + " tree 1\n"},
		"negative size": {first + b + " blob -1\n"}, "missing header": {first},
		"extra header": {headers + second}, "bad frame": {headers, body + "x"},
	} {
		t.Run(name, func(t *testing.T) {
			tree := fixture(t, replies...)
			if _, err := tree.snapshot(); err == nil || len(tree.blobs) != 1 {
				t.Fatalf("invalid batch: %v, cached %d", err, len(tree.blobs))
			}
		})
	}
	t.Run("invalid UTF-8", func(t *testing.T) {
		tree := fixture(t, headers, first+"a\n\n"+second+"\xff\n")
		if _, err := tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
			t.Fatalf("UTF-8: %v", err)
		}
	})
	for name, entries := range map[string][]treeEntry{
		"sibling alias": {{"copy", "100755", a}, {"COPY", "100644", b}},
		"symlink":       {{"copy", "120000", a}}, "missing input": nil,
	} {
		t.Run(name, func(t *testing.T) {
			tree := fixture(t)
			tree.trees[tree.head]["copy"] = entries
			if _, err := tree.snapshot(); !errors.Is(err, errSnapshotPaths) {
				t.Fatalf("path: %v", err)
			}
		})
	}
}
