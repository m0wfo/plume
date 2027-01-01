package message

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func lines(s ...string) []byte { return []byte(strings.Join(s, "\r\n")) }

// describe returns the IDs of parts.
func describe(parts []*Part) string {
	var ids []string
	for _, p := range parts {
		ids = append(ids, p.ID)
	}
	return strings.Join(ids, " ")
}

// TestBodies uses the example of RFC 8621 section 4.1.4.
func TestBodies(t *testing.T) {
	leaf := func(header ...string) string { return strings.Join(header, "\r\n") + "\r\n\r\nx" }
	multi := func(kind string, parts ...string) string {
		b := fmt.Sprintf("b%d", strings.Count(strings.Join(parts, ""), "boundary"))
		return "Content-Type: multipart/" + kind + "; boundary=" + b + "\r\n\r\n--" + b + "\r\n" +
			strings.Join(parts, "\r\n--"+b+"\r\n") + "\r\n--" + b + "--\r\n"
	}
	raw := multi("mixed",
		leaf("Content-Type: text/plain", "Content-Disposition: inline"), // 1, A
		multi("mixed",
			multi("alternative",
				multi("mixed",
					leaf("Content-Type: text/plain", "Content-Disposition: inline"), // 2, B
					leaf("Content-Type: image/jpeg", "Content-Disposition: inline"), // 3, C
					leaf("Content-Type: text/plain", "Content-Disposition: inline"), // 4, D
				),
				multi("related",
					leaf("Content-Type: text/html"),  // 5, E
					leaf("Content-Type: image/jpeg"), // 6, F
				),
			),
			leaf("Content-Type: image/jpeg", "Content-Disposition: attachment"), // 7, G
			leaf("Content-Type: application/x-excel"),                           // 8, H
			leaf("Content-Type: message/rfc822"),                                // 9, J
		),
		leaf("Content-Type: text/plain", "Content-Disposition: inline"), // 10, K
	)
	m := Parse([]byte(raw))
	text, html, attachments := m.Bodies()
	if got, want := describe(text), "1 2 3 4 10"; got != want {
		t.Errorf("text = %s, want %s", got, want)
	}
	if got, want := describe(html), "1 5 10"; got != want {
		t.Errorf("html = %s, want %s", got, want)
	}
	if got, want := describe(attachments), "3 6 7 8 9"; got != want {
		t.Errorf("attachments = %s, want %s", got, want)
	}
	if !m.HasAttachment() {
		t.Error("it has no attachment")
	}
}

func TestContent(t *testing.T) {
	m := Parse(lines(
		"Subject: x", "Content-Type: multipart/mixed; boundary=\"a b\"", "",
		"preamble", "--a b",
		"Content-Type: text/plain; charset=iso-8859-1", "Content-Transfer-Encoding: quoted-printable", "", "caf=E9=", "!", "--a b",
		"Content-Type: text/html", "Content-Transfer-Encoding: BASE64", "", "PGI+SGk8L2I+", "--a b  ",
		"Content-Type: text/plain; charset=nonsense", "", "odd", "--a bc", "--a b",
		"Content-Type: application/pdf; name=\"=?utf-8?B?w6kucGRm?=\"",
		"Content-Disposition: attachment; filename*=utf-8''%C3%A9%20%3B.pdf", "Content-Id: <c@x>", "", "%PDF",
		"--a b--", "epilogue",
	))
	type want struct {
		text string
		ok   bool
	}
	for i, w := range []want{{"café!", true}, {"<b>Hi</b>", true}, {"odd\n--a bc", false}, {"%PDF", true}} {
		if text, ok := m.Parts[i].Text(); text != w.text || ok != w.ok {
			t.Errorf("part %d = %q, %v", i+1, text, ok)
		}
	}
	if p := m.Find("4"); p.Name != "é ;.pdf" || p.Disposition != "attachment" || p.CID != "c@x" {
		t.Errorf("part 4 = %+v", p)
	}
	if got := m.Preview(); got != "café! Hi odd --a bc" {
		t.Errorf("preview = %q", got)
	}
}

func TestMalformed(t *testing.T) {
	nested := ""
	for i := range 100 {
		nested += fmt.Sprintf("Content-Type: multipart/mixed; boundary=b%d\n\n--b%d\n", i, i)
	}
	for name, raw := range map[string]string{
		"empty":              "",
		"only a line break":  "\n",
		"no header":          "Hello there\nYou",
		"no body":            "Subject: x",
		"starts with space":  " x\nSubject: y\n\nz",
		"no boundary":        "Content-Type: multipart/mixed\n\n--\nx",
		"no parts":           "Content-Type: multipart/mixed; boundary=b\n\nx",
		"no end":             "Content-Type: multipart/mixed; boundary=b\n\n--b\n\nx",
		"empty part":         "Content-Type: multipart/mixed; boundary=b\n\n--b\n--b--",
		"bad type":           "Content-Type: ;;;=\n\nx",
		"bad base64":         "Content-Transfer-Encoding: base64\n\n!!!Zm9vY",
		"not UTF-8":          "Subject: \xff\x00\n\n\xff\x00",
		"nested deep":        nested,
		"lots of parts":      "Content-Type: multipart/mixed; boundary=b\n\n" + strings.Repeat("--b\n\nx\n", 5000),
		"unfinished address": "From: \"a <b\nTo: (((\nCc: <\nBcc: \\\n\nx",
	} {
		m := Parse([]byte(raw))
		parts := 0
		m.Walk(func(p *Part) { parts++; p.Text() })
		if parts > maxParts+maxDepth+1 {
			t.Errorf("%s: %d parts", name, parts)
		}
		m.Bodies()
		m.Preview()
		for _, f := range m.Header {
			Text(f.Value)
			GroupedAddresses(f.Value)
		}
	}
	if m := Parse([]byte("Content-Type: text/plain; charset=utf-8; name=a b.txt\n\nx")); m.Charset != "utf-8" || m.Name != "a b.txt" {
		t.Errorf("loose parameters = %+v", m)
	}
}

func TestPreview(t *testing.T) {
	for _, tt := range []struct{ raw, want string }{
		{"\n a\n\n  b\tc ", "a b c"},
		{"Content-Type: text/html\n\n<title>T</title><style>p{}</style><p>Hi&nbsp;<b>y</b>ou<p>&lt;x&gt;<script>a()</script>", "Hi you <x>"},
		{"\n" + strings.Repeat("é", 300), strings.Repeat("é", 256)},
		{"Content-Type: image/png\n\nx", ""},
	} {
		if got := Parse([]byte(tt.raw)).Preview(); got != tt.want {
			t.Errorf("preview of %q = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

func TestPlainText(t *testing.T) {
	m := Parse([]byte("Content-Type: text/html\n\n<p class=c title='A &amp; B'>Hi<img alt=cat src=x><script title=no>x</script>"))
	if got := strings.Join(strings.Fields(m.PlainText()), " "); got != "A & B Hi cat" {
		t.Errorf("text = %q", got)
	}
	if got := m.Preview(); got != "Hi" {
		t.Errorf("preview = %q", got)
	}
}

func TestAddresses(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  []Group
	}{
		{" bob@x", []Group{{Addresses: []Address{{"", "bob@x"}}}}},
		// The example of RFC 8621 section 4.1.2.4.
		{" \"  James Smythe\" <james@example.com>, Friends:\r\n  jane@example.com, =?UTF-8?Q?John_Sm=C3=AEth?=\r\n   <john@example.com>;", []Group{
			{Addresses: []Address{{"James Smythe", "james@example.com"}}},
			{Name: "Friends", Named: true, Addresses: []Address{{"", "jane@example.com"}, {"John Smîth", "john@example.com"}}},
		}},
		{"undisclosed-recipients:;", []Group{{Name: "undisclosed-recipients", Named: true}}},
		{`"Doe, \"J\" <x>" <j@x>, k@x (Kay (the 2nd)), "a b"@x`, []Group{{Addresses: []Address{{`Doe, "J" <x>`, "j@x"}, {"Kay (the 2nd)", "k@x"}, {"", `"a b"@x`}}}}},
		{"<@a,@b:c@d>, , =?utf-8?B?YSwgYg==?= <e@f>", []Group{{Addresses: []Address{{"", "c@d"}, {"a, b", "e@f"}}}}},
		{"", nil},
	} {
		if got := GroupedAddresses(tt.value); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%q = %+v, want %+v", tt.value, got, tt.want)
		}
	}
}

func TestHeaderForms(t *testing.T) {
	m := Parse(lines("Subject: first", "X: a", "subject :  =?utf-8?Q?caf=C3?=\r\n =?utf-8?Q?=A9?=", "Date: Tue, 29 Dec 2026 10:00:00 +0530 (IST)",
		"References: <a@x> junk\r\n\t<b@x>", "List-Post: <mailto:a@x>, <https://x/\r\n y>", "", ""))
	subject, _ := m.Header.Last("SUBJECT")
	if got := Text(subject); got != "café" {
		t.Errorf("subject = %q", got)
	}
	if got := Text("a\tb =?utf-8?Q?c=00=1B=0D=0Ad=C2=85e?="); got != "a b cde" {
		t.Errorf("text with control characters = %q", got)
	}
	if got := m.Header.All("Subject"); len(got) != 2 || got[0] != " first" {
		t.Errorf("subjects = %q", got)
	}
	last := func(name string) string { v, _ := m.Header.Last(name); return v }
	if got := Date(last("Date")); got.Format(time.RFC3339) != "2026-12-29T10:00:00+05:30" {
		t.Errorf("date = %v", got)
	}
	if got := MessageIDs(last("References")); !reflect.DeepEqual(got, []string{"a@x", "b@x"}) {
		t.Errorf("references = %q", got)
	}
	if got := URLs(last("List-Post")); !reflect.DeepEqual(got, []string{"mailto:a@x", "https://x/y"}) {
		t.Errorf("URLs = %q", got)
	}
}
