package utils

import "testing"

func TestParseUnicode(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "普通转义", in: `\u4f60\u597d`, want: "你好"},
		{name: "混合文本", in: `ab\u0063d`, want: "abcd"},
		{name: "末尾反斜杠", in: `abc\`, want: `abc\`},
		{name: "转义不完整", in: `abc\u12`, want: `abc\u12`},
		{name: "非法十六进制", in: `\uzzzz`, want: `\uzzzz`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseUnicode.Do(tt.in); got != tt.want {
				t.Fatalf("ParseUnicode(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
