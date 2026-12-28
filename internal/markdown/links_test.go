package markdown

import "testing"

func TestDocsCheckBackslashBeforeClosingBacktick(t *testing.T) {
	for _, ticks := range []string{"`", "``"} {
		text := ticks + "C:\\" + ticks + " и `[x](y)`, затем \\` и \\[пример](z) [Раздел](guide.md)"
		links := Links([]byte(text))
		if len(links) != 1 || links[0].Target != "guide.md" {
			t.Fatal("Проверка должна видеть только ссылку после примера")
		}
	}
}
