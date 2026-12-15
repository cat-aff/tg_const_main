package telegram

import (
	"slices"
	"strings"
	"testing"
)

// Golden outputs from formatStudioMessage and formatLegacyMessage in telegramScenario.js.
func TestFormat(t *testing.T) {
	for i, tc := range []struct {
		input FormatRequest
		want  string
	}{
		{FormatRequest{Text: ""},
			""},
		{FormatRequest{Text: "**жирний _курсив_ `<код>`**", Formatted: true},
			"<b>жирний </b><b><i>курсив</i></b><b> </b><code>&lt;код&gt;</code>"},
		{FormatRequest{Text: "++підкреслено++ ~~видалено~~ [<мітка>](https://example.test?q=a&z=b)", Formatted: true},
			"<u>підкреслено</u> <s>видалено</s> <a href=\"https://example.test/?q=a&amp;z=b\">&lt;мітка&gt;</a>"},
		{FormatRequest{Text: "**plain** <b> [bad](javascript:alert)"},
			"**plain** &lt;b&gt; [bad](javascript:alert)"},
		{FormatRequest{Text: "[Перейти](example.test) [x](data:text/plain,a) <b>", Legacy: true},
			"<a href=\"https://example.test/\">Перейти</a> [x](data:text/plain,a) &lt;b&gt;"},
		{FormatRequest{Text: "**a\n~~++_b_++~~**", Formatted: true},
			"<b>a\n</b><b><s><u><i>b</i></u></s></b>"},
		{FormatRequest{Text: "[Перейти](example.test) [Профіль](https://admin:pw@example.com) [<тест>](https://Київ.укр/🇺🇦?a=и&b=2)"},
			"[Перейти](example.test) [Профіль](https://admin:pw@example.com) <a href=\"https://xn--b1alf1j.xn--j1amh/%F0%9F%87%BA%F0%9F%87%A6?a=%D0%B8&amp;b=2\">&lt;тест&gt;</a>"},
		{FormatRequest{Text: "[Вхід](   EXAMPLE.test/т ест?#   ) [bad](tg://user?id=12) [x](https://a@b.c) **plain**", Formatted: true, Legacy: true},
			"<a href=\"https://example.test/%D1%82%20%D0%B5%D1%81%D1%82?#\">Вхід</a> [bad](tg://user?id=12) [x](https://a@b.c) **plain**"},
		{FormatRequest{Text: "[ok](HTTPS://Example.com:443/a/../b?q=\"quoted\"&s=т)#т", Formatted: true},
			"<a href=\"https://example.com/b?q=%22quoted%22&amp;s=%D1%82\">ok</a>#т"},
		{FormatRequest{Text: "[x](https://example.com/a\u00a0b) [x](https://example.com/a b) [](https://example.com/) [x](javascript:alert(1))", Formatted: true},
			"[x](https://example.com/a\u00a0b) [x](https://example.com/a b) [](https://example.com/) [x](javascript:alert(1))"},
		{FormatRequest{Text: "**Знижка [тут](https://go.test/CODE_1_F) _і тут_**", Formatted: true},
			"<b>Знижка </b><b><a href=\"https://go.test/CODE_1_F\">тут</a></b><b> </b><b><i>і тут</i></b>"},
		{FormatRequest{Text: "[++клік++](https://example.com) `[]() _a_` _++a++_ <script>\"'</script>", Formatted: true},
			"<a href=\"https://example.com/\">++клік++</a> <code>[]() _a_</code> <i><u>a</u></i> &lt;script&gt;\"'&lt;/script&gt;"},
		{FormatRequest{Text: "**before `CODE`** [x](https://localhost) &lt;font&gt;", Formatted: true},
			"<b>before </b><code>CODE</code> <a href=\"https://localhost/\">x</a> &amp;lt;font&amp;gt;"},
	} {
		got := Format(tc.input)
		if got.HTML != tc.want {
			t.Errorf("case %d: got %q, want %q", i, got.HTML, tc.want)
		}
	}
}

func TestSplitHTML(t *testing.T) {
	full := strings.Repeat("💡", 2048)
	prefix := strings.Repeat("ш", 4095)
	open := `<b><a href="https://test.com/?x=1&amp;y=2">`
	closeTags := "</a></b>"
	for name, tc := range map[string]struct {
		html string
		want []string
	}{
		"empty":                    {"", []string{""}},
		"exact":                    {full, []string{full}},
		"long markup":              {open + full + closeTags, []string{open + full + closeTags}},
		"reopen link before emoji": {open + prefix + "💡" + closeTags, []string{open + prefix + closeTags, open + "💡" + closeTags}},
		"entities":                 {prefix + "&amp;&lt;&gt;&quot;", []string{prefix + "&amp;", "&lt;&gt;&quot;"}},
		"code":                     {"<code>" + full + full + "x</code>", []string{"<code>" + full + "</code>", "<code>" + full + "</code>", "<code>x</code>"}},
		"literal text":             {full + "<abc> &", []string{full, "<abc> &"}},
	} {
		got := SplitHTML(tc.html)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: wrong split, got %d parts, want %d", name, len(got), len(tc.want))
		}
	}
}
