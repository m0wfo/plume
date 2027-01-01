package message

import (
	"io"
	"mime"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-message/charset"
	"golang.org/x/text/unicode/norm"
)

// Header has the fields of a header in their order.
type Header []Field

// Field is a header field. Its value is exactly what follows the colon, including
// line breaks.
type Field struct{ Name, Value string }

// Last returns the value of the last field with a name, ignoring case.
func (h Header) Last(name string) (value string, ok bool) {
	all := h.All(name)
	if len(all) == 0 {
		return "", false
	}
	return all[len(all)-1], true
}

// All returns the values of the fields with a name, ignoring case.
func (h Header) All(name string) []string {
	var values []string
	for _, field := range h {
		if strings.EqualFold(field.Name, name) {
			values = append(values, field.Value)
		}
	}
	return values
}

// ValidFieldName reports whether a header field can have this name.
func ValidFieldName(name string) bool {
	return name != "" && !strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' || r > '~' || r == ':' })
}

// The functions below read a field's value in the forms that RFC 8621 section
// 4.1.2 defines.

// Raw returns the value as it is, but as valid text.
func Raw(value string) string { return strings.ReplaceAll(validText(value), "\x00", "") }

var words = mime.WordDecoder{CharsetReader: func(name string, r io.Reader) (io.Reader, error) { return charset.Reader(name, r) }}

// Text returns the value on one line, with encoded words decoded.
func Text(value string) string {
	value = strings.TrimSpace(unfold(value))
	if decoded, err := words.DecodeHeader(value); err == nil {
		value = decoded
	}
	// Encoded words can contain anything, and so can quotes.
	return norm.NFC.String(strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		} else if unicode.IsControl(r) {
			return -1
		}
		return r
	}, validText(value)))
}

func unfold(value string) string { return strings.NewReplacer("\r", "", "\n", "").Replace(value) }

// messageID is more tolerant than RFC 5322, because real message IDs are often
// not quite valid.
var messageID = regexp.MustCompile(`<([^<>\s]+)>`)

// MessageIDs returns the message IDs without angle brackets, or nil if there are
// none.
func MessageIDs(value string) []string {
	var ids []string
	for _, match := range messageID.FindAllStringSubmatch(Raw(value), -1) {
		ids = append(ids, match[1])
	}
	return ids
}

var bracketed = regexp.MustCompile(`<([^<>]+)>`)

// URLs returns what is in angle brackets, as in List-Unsubscribe, or nil.
func URLs(value string) []string {
	var urls []string
	for _, match := range bracketed.FindAllStringSubmatch(Raw(value), -1) {
		urls = append(urls, strings.Join(strings.Fields(match[1]), ""))
	}
	return urls
}

// Date returns the time in the sender's time zone, or the zero time.
func Date(value string) time.Time {
	t, err := mail.ParseDate(strings.TrimSpace(unfold(value)))
	if err != nil {
		return time.Time{}
	}
	if _, offset := t.Zone(); t.Year() < 1 || t.Year() > 9998 || offset%60 != 0 || offset <= -24*3600 || offset >= 24*3600 {
		return time.Time{} // it can't be written in other formats
	}
	return t
}

// Address is a mailbox of someone else. The name can be empty.
type Address struct{ Name, Email string }

// Group is a list of addresses that can have a name.
type Group struct {
	Name      string
	Named     bool // false for addresses that are in no group
	Addresses []Address
}

// Addresses returns all addresses, in groups or not.
func Addresses(value string) []Address {
	var addresses []Address
	for _, group := range GroupedAddresses(value) {
		addresses = append(addresses, group.Addresses...)
	}
	return addresses
}

// GroupedAddresses returns the addresses in their groups. Consecutive addresses
// that are in no group are together.
func GroupedAddresses(value string) []Group {
	var (
		s      = unfold(value)
		groups []Group
		// The current address. display is the text without quotes, and plain the text
		// with quotes but without spaces, in case it is the address itself.
		display, plain strings.Builder
		comment, email string
		angle          bool
		inGroup        bool
	)
	flush := func() {
		a := Address{Name: Text(strings.Join(strings.Fields(display.String()), " ")), Email: Raw(email)}
		if !angle {
			a = Address{Name: Text(comment), Email: Raw(plain.String())}
		}
		display.Reset()
		plain.Reset()
		comment, email, angle = "", "", false
		if a.Email == "" && a.Name == "" {
			return
		}
		if !inGroup && (len(groups) == 0 || groups[len(groups)-1].Named) {
			groups = append(groups, Group{})
		}
		last := &groups[len(groups)-1]
		last.Addresses = append(last.Addresses, a)
	}
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '"':
			end := closing(s, i, '"')
			display.WriteString(unescape(s[i+1 : end]))
			plain.WriteString(s[i:min(end+1, len(s))])
			i = end + 1
		case c == '(':
			end := closing(s, i, ')')
			comment = unescape(s[i+1 : end])
			display.WriteByte(' ')
			i = end + 1
		case c == '<':
			end := closing(s, i, '>')
			email = strings.Join(strings.Fields(s[i+1:end]), "")
			if strings.HasPrefix(email, "@") { // an old-style route
				if _, rest, ok := strings.Cut(email, ":"); ok {
					email = rest
				}
			}
			angle = true
			i = end + 1
		case c == ',':
			flush()
			i++
		case c == ';':
			flush()
			inGroup = false
			i++
		case c == ':' && !angle && !inGroup:
			name := Text(strings.Join(strings.Fields(display.String()), " "))
			display.Reset()
			plain.Reset()
			comment = ""
			groups = append(groups, Group{Name: name, Named: true})
			inGroup = true
			i++
		default:
			if !angle {
				display.WriteByte(c)
				if c != ' ' && c != '\t' {
					plain.WriteByte(c)
				}
			}
			i++
		}
	}
	flush()
	return groups
}

// closing returns the index of the character that ends what starts at i, or the
// length of s. Comments can be nested, and quotes can contain anything.
func closing(s string, i int, end byte) int {
	depth, quoted := 0, false
	for j := i + 1; j < len(s); j++ {
		switch c := s[j]; {
		case c == '\\' && end != '>':
			j++
		case end == '>' && c == '"':
			quoted = !quoted
		case quoted:
		case end == ')' && c == '(':
			depth++
		case c == end && depth > 0:
			depth--
		case c == end:
			return j
		}
	}
	return len(s)
}

// unescape undoes the backslashes in a quoted string or a comment.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		out.WriteByte(s[i])
	}
	return out.String()
}
