package message

import (
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// htmlText returns the text in HTML, with a space wherever there is a tag that
// isn't about the style of a word.
// Tooltips and what stands in for an image are included only if alternatives is set.
func htmlText(source string, alternatives bool) string {
	var text strings.Builder
	tokens := html.NewTokenizer(strings.NewReader(source))
	var hidden atom.Atom // the element that is being skipped
	// alternative writes what a tag shows instead of itself or when pointed at.
	alternative := func(more bool) {
		for more {
			var key, value []byte
			key, value, more = tokens.TagAttr()
			if name := string(key); alternatives && hidden == 0 && (name == "alt" || name == "title") && len(value) > 0 {
				text.WriteString(" " + string(value) + " ")
			}
		}
	}
	for {
		switch tokens.Next() {
		case html.ErrorToken: // also the end
			return text.String()
		case html.TextToken:
			if hidden == 0 {
				text.Write(tokens.Text())
			}
		case html.StartTagToken:
			name, more := tokens.TagName()
			tag := atom.Lookup(name)
			switch tag {
			case atom.Script, atom.Style, atom.Title:
				if hidden == 0 {
					hidden = tag
				}
			}
			separate(&text, tag)
			alternative(more)
		case html.EndTagToken:
			name, _ := tokens.TagName()
			tag := atom.Lookup(name)
			if tag == hidden {
				hidden = 0
			}
			separate(&text, tag)
		case html.SelfClosingTagToken:
			name, more := tokens.TagName()
			separate(&text, atom.Lookup(name))
			alternative(more)
		}
	}
}

func separate(text *strings.Builder, tag atom.Atom) {
	switch tag {
	case atom.A, atom.B, atom.Em, atom.Font, atom.I, atom.S, atom.Span, atom.Strong, atom.Sub, atom.Sup, atom.U:
	default:
		text.WriteByte(' ')
	}
}
