package jmapd

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"

	"github.com/m0wfo/plume/internal/store"
)

// roles are the roles that clients can give to a mailbox.
var roles = []store.Role{store.Inbox, store.Drafts, store.Sent, store.Archive, store.Junk, store.Trash}

// orNull returns nil for the zero value, which becomes null in JSON.
func orNull[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

func mailboxObject(m store.Mailbox) object {
	own := m.Role != store.Inbox
	return object{
		"id":            m.ID,
		"name":          m.Name,
		"parentId":      orNull(m.ParentID),
		"role":          orNull(m.Role),
		"sortOrder":     m.SortOrder,
		"totalEmails":   m.Counts.Emails,
		"unreadEmails":  m.Counts.UnreadEmails,
		"totalThreads":  m.Counts.Threads,
		"unreadThreads": m.Counts.UnreadThreads,
		"isSubscribed":  m.IsSubscribed,
		"myRights": object{
			"mayReadItems":   true,
			"mayAddItems":    true,
			"mayRemoveItems": true,
			"maySetSeen":     true,
			"maySetKeywords": true,
			"mayCreateChild": true,
			"mayRename":      own,
			"mayDelete":      own,
			"maySubmit":      false,
		},
	}
}

// countProperties are those that change when only the emails in a mailbox do.
var countProperties = []string{"totalEmails", "unreadEmails", "totalThreads", "unreadThreads"}

func (c *call) mailboxGet(args getArgs) (any, error) {
	mailboxes, state, err := c.account.Mailboxes(c.ctx)
	if err != nil {
		return nil, err
	}
	r := getResponse{AccountID: c.id, State: stateString(state)}
	var ids []string
	if args.IDs != nil {
		if ids, err = uniqueIDs(*args.IDs); err != nil {
			return nil, err
		}
	} else {
		for _, m := range mailboxes {
			ids = append(ids, string(m.ID))
		}
	}
	for _, id := range ids {
		id = c.realID(id)
		i := slices.IndexFunc(mailboxes, func(m store.Mailbox) bool { return string(m.ID) == id })
		if i < 0 {
			r.NotFound = append(r.NotFound, id)
			continue
		}
		o, err := pick(mailboxObject(mailboxes[i]), args.Properties)
		if err != nil {
			return nil, err
		}
		r.List = append(r.List, o)
	}
	return r, nil
}

func (c *call) mailboxChanges(args changesArgs) (any, error) {
	changes, r, err := listChanges(c, args, c.account.MailboxChanges)
	if err != nil {
		return nil, err
	}
	var properties any
	if changes.CountsOnly {
		properties = countProperties
	}
	return struct {
		changesResponse[store.MailboxID]
		UpdatedProperties any `json:"updatedProperties"`
	}{r, properties}, nil
}

type mailboxFilter struct {
	ParentID     jsontext.Value `json:"parentId"` // can be null, like the role
	Name         *string        `json:"name"`
	Role         jsontext.Value `json:"role"`
	HasAnyRole   *bool          `json:"hasAnyRole"`
	IsSubscribed *bool          `json:"isSubscribed"`
}

func (f *mailboxFilter) match(m store.Mailbox) verdict {
	is := func(want jsontext.Value, have string) bool {
		if want == nil {
			return true
		}
		var text string // stays empty for null
		return json.Unmarshal(want, &text) == nil && text == have
	}
	return verdictOf(is(f.ParentID, string(m.ParentID)) &&
		(f.Name == nil || strings.Contains(strings.ToLower(m.Name), strings.ToLower(*f.Name))) &&
		is(f.Role, string(m.Role)) &&
		(f.HasAnyRole == nil || *f.HasAnyRole == (m.Role != "")) &&
		(f.IsSubscribed == nil || *f.IsSubscribed == m.IsSubscribed))
}

func (c *call) mailboxQuery(args struct {
	queryArgs
	SortAsTree   bool `json:"sortAsTree"`
	FilterAsTree bool `json:"filterAsTree"`
}) (any, error) {
	filter, err := parseFilter[mailboxFilter](args.Filter, 0)
	if err != nil {
		return nil, err
	}
	for _, s := range args.Sort {
		if !slices.Contains([]string{"sortOrder", "name", "parentId"}, s.Property) || s.Collation != "" {
			return nil, &methodError{Type: "unsupportedSort"}
		}
	}
	mailboxes, state, err := c.account.Mailboxes(c.ctx)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(mailboxes, func(a, b store.Mailbox) int {
		for _, s := range args.Sort {
			var order int
			switch s.Property {
			case "sortOrder":
				order = cmp.Compare(a.SortOrder, b.SortOrder)
			case "name":
				order = cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
			case "parentId":
				order = cmp.Compare(a.ParentID, b.ParentID)
			}
			if order != 0 {
				return order * s.direction()
			}
		}
		return 0
	})

	children := make(map[store.MailboxID][]store.Mailbox)
	for _, m := range mailboxes {
		children[m.ParentID] = append(children[m.ParentID], m)
	}
	matches := make(map[store.MailboxID]bool)
	var inTree []store.Mailbox
	var visit func(parent store.MailboxID, shown bool)
	visit = func(parent store.MailboxID, shown bool) {
		for _, m := range children[parent] {
			inTree = append(inTree, m)
			ok := filter.match(func(f *mailboxFilter) verdict { return f.match(m) }) == yes
			ok = ok && (shown || !args.FilterAsTree)
			matches[m.ID] = ok
			visit(m.ID, ok)
		}
	}
	visit("", true)
	if args.SortAsTree {
		mailboxes = inTree
	}
	var ids []string
	for _, m := range mailboxes {
		if matches[m.ID] {
			ids = append(ids, string(m.ID))
		}
	}
	r, err := page(ids, args.queryArgs)
	r.AccountID, r.QueryState = c.id, stateString(state)
	return r, err
}

// mailboxQueryChanges makes the client repeat the query, which costs little.
func (c *call) mailboxQueryChanges(struct {
	queryChangesArgs
	SortAsTree   bool `json:"sortAsTree"`
	FilterAsTree bool `json:"filterAsTree"`
}) (any, error) {
	return nil, errCannotCalculate
}

func (c *call) mailboxSet(args struct {
	setArgs
	RemoveEmails bool `json:"onDestroyRemoveEmails"`
}) (any, error) {
	r, err := c.beginSet(args.IfInState, len(args.Create)+len(args.Update)+len(args.Destroy))
	if err != nil {
		return nil, err
	}

	// A mailbox can be inside another new one, which then has to come first.
	parentOf := func(key string) string {
		var m struct {
			ParentID string `json:"parentId"`
		}
		_ = json.Unmarshal(args.Create[key], &m) // reported later
		return strings.TrimPrefix(m.ParentID, "#")
	}
	for waiting := sortedKeys(args.Create); len(waiting) > 0; {
		ready := slices.IndexFunc(waiting, func(key string) bool { return !slices.Contains(waiting, parentOf(key)) })
		ready = max(ready, 0) // in a circle, the first one fails
		key := waiting[ready]
		waiting = slices.Delete(waiting, ready, ready+1)
		m, err := c.createMailbox(args.Create[key])
		if err != nil {
			r.NotCreated[key] = c.mailboxFailure(err)
			continue
		}
		c.created[key] = string(m.ID)
		r.Created[key] = mailboxObject(m)
	}

	for _, key := range sortedKeys(args.Update) {
		id := c.realID(key)
		if slices.ContainsFunc(args.Destroy, func(d string) bool { return c.realID(d) == id }) {
			r.NotUpdated[key] = &setError{Type: "willDestroy"}
		} else if err := c.updateMailbox(store.MailboxID(id), args.Update[key]); err != nil {
			r.NotUpdated[key] = c.mailboxFailure(err)
		} else {
			r.Updated[id] = nil
		}
	}

	// A mailbox can only go after those inside it, so go on while anything does.
	waiting := slices.Clone(args.Destroy)
	for progress := true; progress; {
		progress = false
		waiting = slices.DeleteFunc(waiting, func(key string) bool {
			id := c.realID(key)
			if err := c.account.DestroyMailbox(c.ctx, store.MailboxID(id), args.RemoveEmails); err != nil {
				r.NotDestroyed[key] = c.mailboxFailure(err)
				return !errors.Is(err, store.ErrMailboxChildren)
			}
			delete(r.NotDestroyed, key)
			r.Destroyed = append(r.Destroyed, id)
			progress = true
			return true
		})
	}
	return r, c.endSet(&r)
}

func (c *call) createMailbox(raw jsontext.Value) (store.Mailbox, error) {
	var m struct {
		Name         string     `json:"name"`
		ParentID     string     `json:"parentId"`
		Role         store.Role `json:"role"`
		SortOrder    uint32     `json:"sortOrder"`
		IsSubscribed bool       `json:"isSubscribed"`
	}
	m.IsSubscribed = true
	if err := json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)); err != nil {
		return store.Mailbox{}, &setError{Type: "invalidProperties", Description: err.Error()}
	}
	if m.Role != "" && !slices.Contains(roles, m.Role) {
		return store.Mailbox{}, invalidProperty("role", "there is no role %s", m.Role)
	}
	return c.account.CreateMailbox(c.ctx, store.NewMailbox{
		Name:         m.Name,
		ParentID:     store.MailboxID(c.realID(m.ParentID)),
		Role:         m.Role,
		SortOrder:    m.SortOrder,
		IsSubscribed: m.IsSubscribed,
	})
}

func (c *call) updateMailbox(id store.MailboxID, patch map[string]jsontext.Value) error {
	var u store.MailboxUpdate
	for _, name := range sortedKeys(patch) {
		value := patch[name]
		var err error
		switch name {
		case "name":
			err = decodeInto(value, &u.Name)
		case "parentId":
			err = decodeInto(value, &u.ParentID)
			if err == nil {
				*u.ParentID = store.MailboxID(c.realID(string(*u.ParentID)))
			}
		case "role":
			err = decodeInto(value, &u.Role)
			if err == nil && *u.Role != "" && !slices.Contains(roles, *u.Role) {
				return invalidProperty(name, "there is no role %s", *u.Role)
			}
		case "sortOrder":
			err = decodeInto(value, &u.SortOrder)
		case "isSubscribed":
			err = decodeInto(value, &u.IsSubscribed)
		default:
			mailboxes, _, err := c.account.Mailboxes(c.ctx)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(mailboxes, func(m store.Mailbox) bool { return m.ID == id })
			if i < 0 {
				return store.ErrNoMailbox
			}
			if !sameValue(mailboxObject(mailboxes[i]), name, value) {
				return invalidProperty(name, "it can't be changed")
			}
		}
		if err != nil {
			return invalidProperty(name, "%v", err)
		}
	}
	_, err := c.account.UpdateMailbox(c.ctx, id, u)
	return err
}

// decodeInto sets a pointer to a new value. Null gives the zero value.
func decodeInto[T any](raw jsontext.Value, to **T) error {
	*to = new(T)
	return json.Unmarshal(raw, *to)
}

// sameValue reports whether an object has this value already. Clients may send
// whole objects back, including what they can't change.
func sameValue(o object, name string, value jsontext.Value) bool {
	current, ok := o[name]
	if !ok {
		return false
	}
	have, err := json.Marshal(current)
	want := value.Clone()
	return err == nil && (*jsontext.Value)(&have).Canonicalize() == nil && want.Canonicalize() == nil && string(have) == string(want)
}

func (c *call) mailboxFailure(err error) *setError {
	switch {
	case errors.Is(err, store.ErrMailboxName):
		return invalidProperty("name", "%v", err)
	case errors.Is(err, store.ErrMailboxExists):
		return &setError{Type: "invalidProperties", Properties: []string{"name", "role"}, Description: err.Error()}
	case errors.Is(err, store.ErrMailboxParent):
		return invalidProperty("parentId", "%v", err)
	case errors.Is(err, store.ErrMailboxInbox):
		return &setError{Type: "forbidden", Description: err.Error()}
	case errors.Is(err, store.ErrMailboxChildren):
		return &setError{Type: "mailboxHasChild"}
	case errors.Is(err, store.ErrMailboxEmails):
		return &setError{Type: "mailboxHasEmail"}
	}
	return c.setFailure(err)
}
