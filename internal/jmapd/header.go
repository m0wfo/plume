package jmapd

import (
	"strings"

	"github.com/m0wfo/plume/internal/message"
)

// headerProperty is a property such as header:List-Id:asText:all.
type headerProperty struct {
	name string
	form string // such as asText, or asRaw
	all  bool
}

// headerForms has the form, other than asRaw, that fields from RFC 5322 and RFC
// 2369 can have. Others can have any.
var headerForms = map[string]string{
	"subject": "asText", "comments": "asText", "keywords": "asText", "list-id": "asText",
	"from": "asAddresses", "sender": "asAddresses", "reply-to": "asAddresses", "to": "asAddresses", "cc": "asAddresses", "bcc": "asAddresses",
	"resent-from": "asAddresses", "resent-sender": "asAddresses", "resent-reply-to": "asAddresses",
	"resent-to": "asAddresses", "resent-cc": "asAddresses", "resent-bcc": "asAddresses",
	"message-id": "asMessageIds", "in-reply-to": "asMessageIds", "references": "asMessageIds", "resent-message-id": "asMessageIds",
	"date": "asDate", "resent-date": "asDate",
	"list-help": "asURLs", "list-unsubscribe": "asURLs", "list-subscribe": "asURLs", "list-post": "asURLs", "list-owner": "asURLs", "list-archive": "asURLs",
	"return-path": "", "received": "",
}

func parseHeaderProperty(property string) (headerProperty, error) {
	parts := strings.Split(strings.TrimPrefix(property, "header:"), ":")
	p := headerProperty{name: parts[0], form: "asRaw"}
	parts = parts[1:]
	if len(parts) > 0 && parts[0] != "all" {
		p.form = parts[0]
		parts = parts[1:]
	}
	if len(parts) > 0 && parts[0] == "all" {
		p.all = true
		parts = parts[1:]
	}
	if len(parts) > 0 || !message.ValidFieldName(p.name) {
		return p, invalidArguments("%s is not a header property", property)
	}
	switch p.form {
	case "asRaw":
		return p, nil
	case "asText", "asAddresses", "asGroupedAddresses", "asMessageIds", "asDate", "asURLs":
	default:
		return p, invalidArguments("there is no form %s", p.form)
	}
	allowed, known := headerForms[strings.ToLower(p.name)]
	if known && p.form != allowed && !(p.form == "asGroupedAddresses" && allowed == "asAddresses") {
		return p, invalidArguments("%s can't have the form %s", p.name, p.form)
	}
	return p, nil
}

// value returns the property for a header.
func (p headerProperty) value(h message.Header) any {
	if p.all {
		values := []any{}
		for _, v := range h.All(p.name) {
			values = append(values, p.convert(v))
		}
		return values
	}
	if v, ok := h.Last(p.name); ok {
		return p.convert(v)
	}
	return nil
}

func (p headerProperty) convert(value string) any {
	switch p.form {
	case "asText":
		return message.Text(value)
	case "asAddresses":
		if addresses := message.Addresses(value); addresses != nil {
			return addressObjects(addresses)
		}
		return []object{}
	case "asGroupedAddresses":
		groups := []object{}
		for _, g := range message.GroupedAddresses(value) {
			o := object{"name": nil, "addresses": []object{}}
			if g.Named {
				o["name"] = g.Name
			}
			if g.Addresses != nil {
				o["addresses"] = addressObjects(g.Addresses)
			}
			groups = append(groups, o)
		}
		return groups
	case "asMessageIds":
		return listOrNull(message.MessageIDs(value))
	case "asDate":
		return dateOrNull(message.Date(value))
	case "asURLs":
		return listOrNull(message.URLs(value))
	}
	return message.Raw(value)
}
