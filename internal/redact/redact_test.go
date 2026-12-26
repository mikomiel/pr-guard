package redact

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// All secrets are made up. They are joined here, so that no scanner reports them.
var (
	token = "synthetic-" + "token-value"
	body  = strings.Repeat("a1B2", 10)
)

func TestText(t *testing.T) {
	key := "-----BEGIN RSA " + "PRIVATE KEY-----\nc3ludGhldGlj\n"
	for _, test := range []struct{ in, want string }{
		{"plain\ttext\nwith lines, ü and 1 < 2", "plain\ttext\nwith lines, ü and 1 < 2"},
		{"a " + token + " b", "a [removed] b"},
		{"a\r\n\x00\x07b\x7f\u0085", "a\nb"},
		{"\x1b[38:2::255:0:0mred\x1b[0m\x1b[K \u009b32mgreen\u009bm", "red green"},
		{"a \x1b]8;;https://example.com\x07link", codes},
		{"a\u009b2Jb", codes},
		{"a\u0090b", codes},
		{"a\x1b", codes},
		{"a\u200bb\u202ec\u2066d\ufeff\u00ade\U000e0041\ufe0f\u3164\u2028f\xff", "abcdef"},
		// A split secret is found.
		{token[:4] + "\x00" + token[4:], "[removed]"},
		{token[:4] + "\x1b[0m" + token[4:], "[removed]"},
		{token[:4] + "\u200b" + token[4:], "[removed]"},
		{token[:4] + "\xff" + token[4:], "[removed]"},
		{"gh\x01p_" + body, "[removed]"},
		{"ghp_" + body + " gho_" + body, "[removed] [removed]"},
		{"github_" + "pat_" + body, "[removed]"},
		{"a ghs_" + "123456_eyJ" + body + ".eyJ" + body + ".c2ln-_x b", "a [removed] b"},
		{"glpat-" + body, "[removed]"},
		{"id AKIA" + "ABCDEFGHIJKLMNOP.", "id [removed]."},
		{"AIza" + body[:35], "[removed]"},
		{"ya29." + body, "[removed]"},
		{"xoxb-" + "1234567890-abc", "[removed]"},
		{"a\n" + key + "-----END RSA PRIVATE KEY-----\nb", "a\n[removed]\nb"},
		{"a\n" + key + "no end", "a\n[removed]"},
		{"Authorization: token " + body, "Authorization: [removed]"},
		{"Authorization: Negotiate abc\nnext", "Authorization: [removed]\nnext"},
		{"AUTHORIZATION=abc", "AUTHORIZATION= [removed]"},
		{`Proxy-Authorization: Digest username="a", response="abc"`, "Proxy-Authorization: [removed]"},
		{`{"Authorization": "Digest response=\"abc\"", "n": 1}`, `{"Authorization": [removed]`},
		{`'authorization': 'abc'def'`, `'authorization': [removed]`},
		{`{\"authorization\":\"abc\"}`, `{\"authorization\": [removed]`},
		{"**Authorization**: token abc", "**Authorization**: [removed]"},
		{"**Authorization:** `ApiKey abc`", "**Authorization: [removed]"},
		// A color code inside a value.
		{"ghp_" + body[:20] + "\x1b[0m" + body[20:], "[removed]"},
		{"Bearer " + body[:16] + "\x1b[0m" + body[16:], "Bearer [removed]"},
		{"Auth\x1b[1morization: abc", "Authorization: [removed]"},
		{"https://user:p\x1b[ma@192.0.2.1", "https://[removed]@192.0.2.1"},
		{"/ho" + "me/al\x1b[0mice\x1b[0m", "/home/[removed]"},
		// A code that can take or split a value.
		{"\x1b[" + token, codes},
		{"ghp_\x1b[" + body, codes},
		{"ghp_\x1b]" + body, codes},
		{token[:4] + "\x1b(B" + token[4:], codes},
		{"send Bearer " + body + " now", "send Bearer [removed] now"},
		{"basic " + body, "basic [removed]"},
		{"a basic test, the bearer of news", "a basic test, the bearer of news"},
		{"https://user:pa@ss@192.0.2.1/x git+ssh://git@forge.example/r", "https://[removed]@192.0.2.1/x git+ssh://[removed]@forge.example/r"},
		{"https://forge.example/a@b me@example.com", "https://forge.example/a@b me@example.com"},
		{"https://forge.example/?page=2&access_token=abc&X-Amz-Signature=d#e", "https://forge.example/?page=2&access_token=[removed]&X-Amz-Signature=[removed]#e"},
		{"https://forge.example/#access_token=abc&amp;client_secret=d g", "https://forge.example/#access_token=[removed]&amp;client_secret=[removed] g"},
		{"https://forge.example/?monkey=1&api-key=a&X-Goog-Signature=b", "https://forge.example/?monkey=1&api-key=[removed]&X-Goog-Signature=[removed]"},
		{"/ho" + "me/alice/x /Users/bob. /mnt/c/Users/carol", "/home/[removed]/x /Users/[removed] /mnt/c/Users/[removed]"},
		{"'/ho" + "me/o'brien/x' /home/bob: no", "'/home/[removed]/x' /home/[removed]: no"},
		{`C:\Users\Jane Doe\x "C:\\Users\\jane" d:/users/jo`, `C:\Users\[removed]\x "C:\\Users\\[removed]" d:/users/[removed]`},
		{`"C:\Users\Jane Doe" c:\users\O'Brien\x`, `"C:\Users\[removed]" c:\users\[removed]\x`},
		{"C:\\Users\\Jane Doe\nnext", "C:\\Users\\[removed]\nnext"},
		{strings.Repeat("x", maxInput+1), tooLong},
	} {
		if got := Text(test.in, "", token); got != test.want {
			t.Errorf("%.80q: %q, want %q", test.in, got, test.want)
		}
	}
	if got := Text("abcdef", "abc", "abcdef"); got != removed {
		t.Errorf("a part of the longer secret stays: %q", got)
	}
	if got := Text("an [", "["); got != "" {
		t.Errorf("a secret inside the marker stays: %q", got)
	}
}

func TestShorten(t *testing.T) {
	for _, test := range []struct {
		in    string
		limit int
		want  string
	}{
		{"üüü", 3, "üüü"},
		{"üüüüüüüüü", 8, "üü [cut]"},
	} {
		if got := Shorten(test.in, test.limit); got != test.want {
			t.Errorf("%q to %d: %q", test.in, test.limit, got)
		}
	}
}

func FuzzText(f *testing.F) {
	f.Add("a "+token, token)
	f.Add("\x1b[31m\x1b]0;\x07https://u:p@h /home/u", "removed")
	f.Add("-----BEGIN PRIVATE KEY-----", "]")
	f.Add("eeee", "e")
	f.Fuzz(func(t *testing.T, in, secret string) {
		// A token is printable ASCII.
		if strings.ContainsFunc(secret, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
			t.Skip()
		}
		got := Text(in, secret)
		if secret != "" && strings.Contains(got, secret) {
			t.Errorf("the secret is in %q", got)
		}
		// One byte can become "[removed]" at most, also a byte of a note.
		if len(got) > len(removed)*(min(len(in), maxInput)+len(codes)) {
			t.Errorf("%d bytes from %d", len(got), len(in))
		}
		if !utf8.ValidString(got) || strings.ContainsFunc(got, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
			t.Errorf("not clean: %q", got)
		}
		if short := Shorten(got, 100); utf8.RuneCountInString(short) > 100 {
			t.Errorf("too long: %q", short)
		}
	})
}

func TestLog(t *testing.T) {
	const secret = "synthetic-marker"
	long := strings.Repeat("x\n", 40000) + secret
	if got := Log(long, secret); !strings.HasSuffix(got, "x\n[removed]") {
		t.Errorf("%.40q", got)
	}
	if got := Log(strings.Repeat("x", MaxLog+1)); got != tooLong {
		t.Errorf("%.40q", got)
	}
}

func TestTail(t *testing.T) {
	// Characters count, not bytes, and the mark counts too.
	for in, want := range map[string]string{"ąęśćżź123456": "ąęśćżź123456", "ąęśćżź1234567": "[cut] 234567"} {
		if got := Tail(in, 12); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
