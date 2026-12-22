package douyu

import "testing"

func TestSTTValueRoundTrip(t *testing.T) {
	tests := []string{
		"普通弹幕",
		"a/b",
		"a@b",
		"@S",
		"@A",
		"@@",
		"x@Sy/z@Az",
	}
	for _, in := range tests {
		t.Run(in, func(t *testing.T) {
			if got := unescapeSTTValue(escapeSTTValue(in)); got != in {
				t.Fatalf("unescapeSTTValue(escapeSTTValue(%q)) = %q", in, got)
			}
		})
	}
}

func TestParseSTTEscapedValue(t *testing.T) {
	got := parseSTT([]byte("type@=chatmsg/txt@=@ASam@Sx/"))
	if got["txt"] != "@Sam/x" {
		t.Fatalf("txt = %q, want %q", got["txt"], "@Sam/x")
	}
}
