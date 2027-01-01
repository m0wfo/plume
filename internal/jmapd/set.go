package jmapd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"

	"github.com/m0wfo/plume/internal/store"
)

func (c *call) emailSet(args setArgs) (any, error) {
	r, err := c.beginSet(args.IfInState, len(args.Create)+len(args.Update)+len(args.Destroy))
	if err != nil {
		return nil, err
	}
	for _, key := range sortedKeys(args.Create) {
		email, err := c.createEmail(args.Create[key])
		if err != nil {
			r.NotCreated[key] = c.setFailure(err)
			continue
		}
		c.created[key] = string(email.ID)
		r.Created[key] = createdEmail(email)
	}

	var destroy []store.EmailID
	for _, key := range args.Destroy {
		if id := store.EmailID(c.realID(key)); !slices.Contains(destroy, id) {
			destroy = append(destroy, id)
		}
	}
	var keys []string
	var updates []store.EmailUpdate
	for _, key := range sortedKeys(args.Update) {
		id := store.EmailID(c.realID(key))
		if slices.Contains(destroy, id) {
			r.NotUpdated[key] = &setError{Type: "willDestroy"}
			continue
		}
		update, err := c.emailUpdate(id, args.Update[key])
		if err != nil {
			r.NotUpdated[key] = c.setFailure(err)
			continue
		}
		keys = append(keys, key)
		updates = append(updates, update)
	}
	// An error that stopped it is also in the results.
	results, _ := c.account.Update(c.ctx, updates)
	for i, result := range results {
		switch {
		case result.Err == nil:
			r.Updated[string(updates[i].ID)] = nil
		case errors.Is(result.Err, store.ErrNoMailbox):
			r.NotUpdated[keys[i]] = invalidProperty("mailboxIds", "there is no such mailbox")
		case errors.Is(result.Err, store.ErrLastMailbox):
			r.NotUpdated[keys[i]] = invalidProperty("mailboxIds", "%v", result.Err)
		default:
			r.NotUpdated[keys[i]] = c.setFailure(result.Err)
		}
	}

	// One by one, so that it is clear which ones are gone if something fails.
	for _, id := range destroy {
		missing, err := c.account.Destroy(c.ctx, []store.EmailID{id})
		if len(missing) > 0 {
			err = store.ErrNoEmail
		}
		if err != nil {
			r.NotDestroyed[string(id)] = c.setFailure(err)
			continue
		}
		r.Destroyed = append(r.Destroyed, string(id))
	}
	return r, c.endSet(&r)
}

// emailUpdate turns a patch into a change for the store. Patches of single
// keywords and mailboxes don't undo what other clients do to the others.
func (c *call) emailUpdate(id store.EmailID, patch map[string]jsontext.Value) (store.EmailUpdate, error) {
	u := store.EmailUpdate{ID: id, HideDeleted: true}
	for _, path := range sortedKeys(patch) {
		value := patch[path]
		name, item, isItem := strings.Cut(path, "/")
		if isItem {
			if _, ok := patch[name]; ok || strings.Contains(item, "/") {
				return u, &setError{Type: "invalidPatch", Description: path + " can't be there"}
			}
			item = unescapePointer(item)
			set := value.Kind() != 'n'
			if set && value.Kind() != 't' {
				return u, invalidProperty(path, "it has to be true or null")
			}
			switch name {
			case "keywords":
				if !validKeyword(item) {
					return u, invalidProperty("keywords", "%q can't be a keyword", item)
				}
				if set {
					u.AddKeywords = append(u.AddKeywords, store.Keyword(item))
				} else {
					u.RemoveKeywords = append(u.RemoveKeywords, store.Keyword(item))
				}
				continue
			case "mailboxIds":
				mailbox := store.MailboxID(c.realID(item))
				if set {
					u.AddTo = append(u.AddTo, mailbox)
				} else {
					u.RemoveFrom = append(u.RemoveFrom, mailbox)
				}
				continue
			}
			return u, &setError{Type: "invalidPatch", Description: path + " can't be changed"}
		}

		var set map[string]bool
		if name == "keywords" || name == "mailboxIds" {
			if err := json.Unmarshal(value, &set); err != nil {
				return u, invalidProperty(name, "%v", err)
			}
		}
		switch name {
		case "keywords":
			keywords, err := keywordList(set)
			if err != nil {
				return u, err
			}
			u.SetKeywords = &keywords
		case "mailboxIds":
			mailboxes, err := c.mailboxIDs(set)
			if err != nil {
				return u, err
			}
			u.SetMailboxes = &mailboxes
		default:
			if same, err := c.sameInEmail(id, name, value); err != nil {
				return u, err
			} else if !same {
				return u, invalidProperty(name, "it can't be changed")
			}
		}
	}
	return u, nil
}

// sameInEmail reports whether an email has a value already.
func (c *call) sameInEmail(id store.EmailID, name string, value jsontext.Value) (bool, error) {
	if checkProperties([]string{name}) != nil {
		return false, nil
	}
	emails, _, err := c.emails([]store.EmailID{id})
	if err != nil {
		return false, err
	} else if len(emails) == 0 {
		return false, store.ErrNoEmail
	}
	o, err := c.emailObject(emails[0], []string{name}, bodyArgs{})
	return err == nil && sameValue(o, name, value), err
}
