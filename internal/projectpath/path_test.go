package projectpath

import "testing"

func TestUnderFold(t *testing.T) {
	const root = "/tmp/Café"
	for _, tc := range []struct {
		name string
		want bool
	}{
		{root, true},
		{"/tmp/CAFE\u0301/docs", true},
		{"/tmp/café-old/docs", false},
		{"/tmp/Café/../other", false},
		{"Café/docs", false},
	} {
		if got := UnderFold(tc.name, root); got != tc.want {
			t.Errorf("UnderFold(%q, %q) = %t, want %t", tc.name, root, got, tc.want)
		}
	}
	if Under("/tmp/CAFE\u0301/docs", root) {
		t.Fatal("Проверка точного пути пропустила папку с другим именем")
	}
}
