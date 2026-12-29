package prompts

const discoveryLookups = `
{"status":"search","queries":["literal path fragment or source text", "..."]} (OR, case insensitive),
{"status":"read","paths":["relative/path", "..."]} for exact existing files,`

const discoveryInstruction = `Explore the task and ALL materials, including images. Choose a minimal self-contained snapshot for the configured checks. Use only these JSON responses:` + discoveryLookups + `
{"status":"ok","findings":["..."],"read":["..."],"code":["..."],"tests":["..."]}.
Use package.history and path hints. Return ok immediately if the scope is clear. Existing targets are read automatically. Otherwise batch known paths in one read and search only for missing context. Search returns paths and optional matching lines. Include relevant callers, shared types, existing contract tests, actual response formats, imports and check inputs in read. Keep code and tests disjoint. Respect explicit writer lists when supplied. New files are allowed within scope. No shell or permission changes. Ask only product questions. When remaining_requests is zero, return the final selection.`

// Discovery задает правила выбора файлов для текущего режима
func Discovery(docs, allowSingleWriter bool) string {
	if docs {
		return ForRole("explore", docs)
	}
	if allowSingleWriter {
		return discoveryInstruction + " Behavior changes require regression tests. For documentation, tests only, or a local change already covered by existing tests, leave the unused writer list empty. Never invent work for a second writer. At least one list must be nonempty."
	}
	return discoveryInstruction + " Both writer lists must be nonempty."
}
