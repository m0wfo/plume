// Package message takes a raw message apart: its header fields, its MIME parts,
// and which of those a reader shows as the text. Mail can be malformed in any way,
// so nothing here fails. It makes the best of what is there.
package message

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/quotedprintable"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-message/charset"
)

const (
	// maxDepth and maxParts stop a message from taking too much work. Multiparts
	// that are nested deeper count as attachments, and further parts are left out.
	maxDepth = 32
	maxParts = 1000
)

// Part is a message, or a part of one.
type Part struct {
	// ID identifies a part in its message. It is empty for a multipart, which has
	// Parts instead of content.
	ID     string
	Header Header
	Parts  []*Part

	Type        string // in lower case, such as text/plain
	Charset     string // empty unless it is text or names one
	Name        string // of the file
	Disposition string // in lower case, such as attachment
	CID         string // without angle brackets
	Language    []string
	Location    string

	encoding string // in lower case
	body     []byte // encoded
}

// Parse takes a raw message apart. The result refers to raw.
func Parse(raw []byte) *Part {
	p := parser{}
	return p.parse(raw, "text/plain", 0)
}

type parser struct{ parts int }

func (p *parser) parse(raw []byte, defaultType string, depth int) *Part {
	header, body := splitHeader(raw)
	part := &Part{Header: header, Type: defaultType, body: body}
	var params map[string]string
	if value, ok := header.Last("Content-Type"); ok {
		if mediaType, ps := parseParams(value); strings.Count(mediaType, "/") == 1 {
			part.Type, params = mediaType, ps
		} else {
			part.Type = "text/plain"
		}
	}
	part.Charset = strings.ToLower(params["charset"])
	if _, typed := header.Last("Content-Type"); part.Charset == "" && (!typed || strings.HasPrefix(part.Type, "text/")) {
		part.Charset = "us-ascii"
	}
	if value, ok := header.Last("Content-Disposition"); ok {
		var ps map[string]string
		part.Disposition, ps = parseParams(value)
		part.Name = Text(ps["filename"])
	}
	if part.Name == "" {
		part.Name = Text(params["name"])
	}
	if value, ok := header.Last("Content-Id"); ok {
		part.CID = strings.Trim(Text(value), "<>")
	}
	if value, ok := header.Last("Content-Language"); ok {
		for _, tag := range strings.Split(Text(value), ",") {
			if tag = strings.TrimSpace(tag); tag != "" {
				part.Language = append(part.Language, tag)
			}
		}
	}
	if value, ok := header.Last("Content-Location"); ok {
		part.Location = strings.Join(strings.Fields(Text(value)), "")
	}
	if value, ok := header.Last("Content-Transfer-Encoding"); ok {
		part.encoding = strings.ToLower(Text(value))
	}

	if part.IsMultipart() {
		if depth < maxDepth {
			childType := "text/plain"
			if part.Type == "multipart/digest" {
				childType = "message/rfc822"
			}
			for _, child := range splitParts(body, params["boundary"], maxParts-p.parts) {
				part.Parts = append(part.Parts, p.parse(child, childType, depth+1))
			}
			part.body = nil
			return part
		}
		part.Type = "application/octet-stream"
	}
	p.parts++
	part.ID = strconv.Itoa(p.parts)
	return part
}

// IsMultipart reports whether the part has other parts instead of content.
func (p *Part) IsMultipart() bool { return strings.HasPrefix(p.Type, "multipart/") }

// Find returns the part with an ID, or nil.
func (p *Part) Find(id string) *Part {
	if p.ID == id && id != "" {
		return p
	}
	for _, child := range p.Parts {
		if found := child.Find(id); found != nil {
			return found
		}
	}
	return nil
}

// Walk calls fn with the part and all those in it.
func (p *Part) Walk(fn func(*Part)) {
	fn(p)
	for _, child := range p.Parts {
		child.Walk(fn)
	}
}

// Content returns the content with the transfer encoding undone, and whether
// all of that worked.
func (p *Part) Content() (content []byte, ok bool) {
	switch p.encoding {
	case "base64":
		return decodeBase64(p.body)
	case "quoted-printable":
		content, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(p.body)))
		if err != nil { // keep what follows the mistake too
			return p.body, false
		}
		return content, true
	case "", "7bit", "8bit", "binary":
		return p.body, true
	}
	return p.body, false
}

// decodeBase64 skips whatever isn't base64, such as line breaks and padding in the
// middle.
func decodeBase64(body []byte) ([]byte, bool) {
	ok := true
	clean := make([]byte, 0, len(body))
	for _, c := range body {
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '+', c == '/':
			clean = append(clean, c)
		case c != '=' && c != '\r' && c != '\n' && c != ' ' && c != '\t':
			ok = false
		}
	}
	if len(clean)%4 == 1 {
		clean, ok = clean[:len(clean)-1], false
	}
	n, err := base64.RawStdEncoding.Decode(clean, clean)
	return clean[:n], ok && err == nil
}

// Text returns the content as text, with LF between lines. It reports whether
// all of it could be decoded.
func (p *Part) Text() (text string, ok bool) {
	content, ok := p.Content()
	switch p.Charset {
	case "", "us-ascii", "ascii", "utf-8", "utf8":
		if utf8.Valid(content) {
			text = string(content)
		} else {
			text, ok = validText(string(content)), false
		}
	default:
		decoded, err := decodeCharset(p.Charset, content)
		if err != nil {
			decoded, ok = content, false
		}
		text = string(decoded)
		if valid := validText(text); valid != text {
			text, ok = valid, false
		}
	}
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\x00", ""), ok
}

func decodeCharset(name string, content []byte) ([]byte, error) {
	r, err := charset.Reader(name, bytes.NewReader(content))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// validText replaces bytes that aren't UTF-8, which databases and JSON refuse.
func validText(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

// Bodies returns the parts to show one after the other, for a reader that prefers
// plain text and for one that prefers HTML, and all other parts. This is what
// RFC 8621 section 4.1.4 suggests.
func (p *Part) Bodies() (text, html, attachments []*Part) {
	sortParts([]*Part{p}, "mixed", false, &text, &html, &attachments)
	return text, html, attachments
}

// sortParts does the work of Bodies. text or html is nil inside an alternative
// that is only for the other.
func sortParts(parts []*Part, multipart string, inAlternative bool, text, html, attachments *[]*Part) {
	textBefore, htmlBefore := -1, -1
	if text != nil {
		textBefore = len(*text)
	}
	if html != nil {
		htmlBefore = len(*html)
	}
	for i, part := range parts {
		if part.IsMultipart() {
			sub := strings.TrimPrefix(part.Type, "multipart/")
			sortParts(part.Parts, sub, inAlternative || sub == "alternative", text, html, attachments)
			continue
		}
		media := isMedia(part.Type)
		shown := part.Disposition != "attachment" &&
			(part.Type == "text/plain" || part.Type == "text/html" || media) &&
			// Only the first part of multipart/related is shown by itself, and text
			// with a file name is an attachment unless it comes first.
			(i == 0 || multipart != "related" && (media || part.Name == ""))
		if !shown {
			*attachments = append(*attachments, part)
			continue
		}
		if multipart == "alternative" {
			switch {
			case part.Type == "text/plain" && text != nil:
				*text = append(*text, part)
			case part.Type == "text/html" && html != nil:
				*html = append(*html, part)
			default:
				*attachments = append(*attachments, part)
			}
			continue
		}
		if inAlternative {
			if part.Type == "text/plain" {
				html = nil
			} else if part.Type == "text/html" {
				text = nil
			}
		}
		if text != nil {
			*text = append(*text, part)
		}
		if html != nil {
			*html = append(*html, part)
		}
		if (text == nil || html == nil) && media {
			*attachments = append(*attachments, part)
		}
	}
	if multipart == "alternative" && text != nil && html != nil {
		// If there is only one kind, both readers get it.
		if len(*text) == textBefore {
			*text = append(*text, (*html)[htmlBefore:]...)
		} else if len(*html) == htmlBefore {
			*html = append(*html, (*text)[textBefore:]...)
		}
	}
}

func isMedia(mediaType string) bool {
	kind, _, _ := strings.Cut(mediaType, "/")
	return kind == "image" || kind == "audio" || kind == "video"
}

// HasAttachment reports whether there is a part that a reader should be told
// about. Images that the text shows don't count.
func (p *Part) HasAttachment() bool {
	_, _, attachments := p.Bodies()
	return slices.ContainsFunc(attachments, func(a *Part) bool {
		return a.Disposition == "attachment" || a.Disposition != "inline" && a.CID == ""
	})
}

// maxPreview is what RFC 8621 allows, in characters.
const maxPreview = 256

// Preview returns the beginning of the text on one line.
func (p *Part) Preview() string {
	parts, _, _ := p.Bodies()
	var preview strings.Builder
	n := 0
	for _, part := range parts {
		if isMedia(part.Type) {
			continue
		}
		for word := range strings.FieldsSeq(part.plainText(false)) {
			if n > 0 {
				preview.WriteByte(' ')
				n++
			}
			for _, r := range word {
				if n >= maxPreview {
					return strings.TrimSpace(preview.String())
				}
				preview.WriteRune(r)
				n++
			}
		}
	}
	return strings.TrimSpace(preview.String())
}

// PlainText returns the text without any HTML, for searching.
func (p *Part) PlainText() string { return p.plainText(true) }

func (p *Part) plainText(alternatives bool) string {
	text, _ := p.Text()
	if p.Type == "text/html" {
		return htmlText(text, alternatives)
	}
	return text
}

// splitHeader returns the header fields, and what follows the empty line.
func splitHeader(raw []byte) (Header, []byte) {
	var header Header
	for len(raw) > 0 {
		for _, empty := range []string{"\n", "\r\n"} {
			if body, ok := bytes.CutPrefix(raw, []byte(empty)); ok {
				return header, body
			}
		}
		end := 0 // of the field, including the line break
		for {
			i := bytes.IndexByte(raw[end:], '\n')
			if i < 0 {
				end = len(raw)
				break
			}
			end += i + 1
			if end == len(raw) || raw[end] != ' ' && raw[end] != '\t' {
				break
			}
		}
		field := raw[:end]
		raw = raw[end:]
		field = bytes.TrimSuffix(bytes.TrimSuffix(field, []byte("\n")), []byte("\r"))
		name, value, ok := bytes.Cut(field, []byte(":"))
		name = bytes.TrimRight(name, " \t")
		if ok && ValidFieldName(string(name)) { // or skip it
			header = append(header, Field{string(name), string(value)})
		}
	}
	return header, raw
}

// splitParts returns the raw parts of a multipart, up to a limit.
func splitParts(body []byte, boundary string, limit int) [][]byte {
	if boundary == "" {
		return nil
	}
	delimiter := []byte("--" + boundary)
	var parts [][]byte
	start := -1 // of the current part
	for pos := 0; pos < len(body); {
		next := len(body)
		if i := bytes.IndexByte(body[pos:], '\n'); i >= 0 {
			next = pos + i + 1
		}
		rest, ok := bytes.CutPrefix(body[pos:next], delimiter)
		rest = bytes.TrimRight(rest, " \t\r\n")
		if !ok || len(rest) != 0 && string(rest) != "--" {
			pos = next
			continue
		}
		if start >= 0 {
			// The line break before the delimiter belongs to it.
			end := max(start, pos-1)
			if end > start && body[end-1] == '\r' {
				end--
			}
			parts = append(parts, body[start:end])
		}
		if len(rest) != 0 || len(parts) >= limit {
			return parts
		}
		start, pos = next, next
	}
	if start >= 0 { // the end is missing
		parts = append(parts, body[start:])
	}
	return parts
}

// looseParam finds parameters in a field that isn't quite valid.
var looseParam = regexp.MustCompile(`(?i);\s*(boundary|charset|name|filename)\s*=\s*(?:"([^"]*)"|([^;]*))`)

// parseParams returns the value of a field such as Content-Type in lower case, and
// its parameters.
func parseParams(value string) (string, map[string]string) {
	value = unfold(value)
	main, params, err := mime.ParseMediaType(value)
	if err == nil {
		return main, params
	}
	main, _, _ = strings.Cut(value, ";")
	params = make(map[string]string)
	for _, match := range looseParam.FindAllStringSubmatch(value, -1) {
		params[strings.ToLower(match[1])] = match[2] + strings.TrimSpace(match[3])
	}
	return strings.ToLower(strings.TrimSpace(main)), params
}
