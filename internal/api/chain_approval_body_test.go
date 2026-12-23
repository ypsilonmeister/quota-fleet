package api

import "testing"

func TestHasLoneSurrogate(t *testing.T) {
	for body, want := range map[string]bool{
		`"\ud83d\ude00"`: false, `"\\ud800"`: false, `"\ufffd \u3042"`: false, "\"\ufffd\"": false,
		`"\ud800"`: true, `"\udc00"`: true, `"\ud800\u0041"`: true, `"\\\ud800"`: true,
	} {
		if got := hasLoneSurrogate([]byte(body)); got != want {
			t.Errorf("%s: %v, want %v", body, got, want)
		}
	}
}
