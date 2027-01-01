package jmapd

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"html"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/m0wfo/plume/internal/message"
	"github.com/m0wfo/plume/internal/store"
)

const (
	// loadBatch is how many envelopes to load at once.
	loadBatch = 500
	// parallelReads is how many raw messages a search reads at the same time.
	parallelReads = 8
)

var emailSortProperties = []string{
	"receivedAt", "sentAt", "size", "from", "to", "subject", "hasKeyword", "allInThreadHaveKeyword", "someInThreadHaveKeyword",
}

type emailFilter struct {
	InMailbox          *string    `json:"inMailbox"`
	InMailboxOtherThan []string   `json:"inMailboxOtherThan"`
	Before             *time.Time `json:"before"`
	After              *time.Time `json:"after"`
	MinSize            *int64     `json:"minSize"`
	MaxSize            *int64     `json:"maxSize"`
	AllInThread        *string    `json:"allInThreadHaveKeyword"`
	SomeInThread       *string    `json:"someInThreadHaveKeyword"`
	NoneInThread       *string    `json:"noneInThreadHaveKeyword"`
	HasKeyword         *string    `json:"hasKeyword"`
	NotKeyword         *string    `json:"notKeyword"`
	HasAttachment      *bool      `json:"hasAttachment"`
	Text               *string    `json:"text"`
	From               *string    `json:"from"`
	To                 *string    `json:"to"`
	CC                 *string    `json:"cc"`
	BCC                *string    `json:"bcc"`
	Subject            *string    `json:"subject"`
	Body               *string    `json:"body"`
	Header             []string   `json:"header"`
}

// candidate is an email that a query looks at. More of it is loaded as needed.
type candidate struct {
	store.Email
	envelope *store.Envelope // nil until loaded
	raw      *message.Part   // nil until loaded
}

// keywordCounts says how many emails of a thread have which keyword.
type keywordCounts struct {
	emails int
	with   map[store.Keyword]int
}

type emailSearch struct {
	filter  *filterNode[emailFilter]
	sort    []comparator
	threads map[store.ThreadID]*keywordCounts // only if something needs it
}

func lowerKeyword(k string) store.Keyword { return store.Keyword(strings.ToLower(k)) }

// match evaluates one condition as far as it can with what is loaded.
func (s *emailSearch) match(f *emailFilter, e *candidate) verdict {
	inMailbox := func(id string) bool {
		return slices.ContainsFunc(e.Placements, func(p store.Placement) bool { return string(p.Mailbox) == id })
	}
	has := func(k string) bool { return slices.Contains(e.Keywords, lowerKeyword(k)) }
	thread := func(k string) (with, emails int) {
		t := s.threads[e.Thread]
		return t.with[lowerKeyword(k)], t.emails
	}
	switch {
	case f.InMailbox != nil && !inMailbox(*f.InMailbox),
		f.InMailboxOtherThan != nil && !slices.ContainsFunc(e.Placements, func(p store.Placement) bool {
			return !slices.Contains(f.InMailboxOtherThan, string(p.Mailbox))
		}),
		f.Before != nil && !e.ReceivedAt.Before(*f.Before),
		f.After != nil && e.ReceivedAt.Before(*f.After),
		f.MinSize != nil && e.Size < *f.MinSize,
		f.MaxSize != nil && e.Size >= *f.MaxSize,
		f.HasKeyword != nil && !has(*f.HasKeyword),
		f.NotKeyword != nil && has(*f.NotKeyword):
		return no
	}
	if f.AllInThread != nil {
		if with, emails := thread(*f.AllInThread); with < emails {
			return no
		}
	}
	if f.SomeInThread != nil {
		if with, _ := thread(*f.SomeInThread); with == 0 {
			return no
		}
	}
	if f.NoneInThread != nil {
		if with, _ := thread(*f.NoneInThread); with > 0 {
			return no
		}
	}

	result := yes
	add := func(v verdict) { result = min(result, v) }
	if f.HasAttachment != nil {
		switch {
		case e.Content.Parser != 0:
			add(verdictOf(e.Content.HasAttachment == *f.HasAttachment))
		case e.raw != nil:
			add(verdictOf(e.raw.HasAttachment() == *f.HasAttachment))
		default:
			add(unknown)
		}
	}
	inEnvelope := func(want *string, field func(*store.Envelope) string) {
		switch {
		case want == nil:
		case e.envelope == nil:
			add(unknown)
		default:
			add(verdictOf(containsAll(*want, field(e.envelope))))
		}
	}
	inEnvelope(f.From, func(v *store.Envelope) string { return addressText(v.From) })
	inEnvelope(f.To, func(v *store.Envelope) string { return addressText(v.To) })
	inEnvelope(f.CC, func(v *store.Envelope) string { return addressText(v.CC) })
	inEnvelope(f.BCC, func(v *store.Envelope) string { return addressText(v.BCC) })
	inEnvelope(f.Subject, func(v *store.Envelope) string { return v.Subject })
	if f.Text != nil {
		switch {
		case e.raw != nil:
			add(verdictOf(containsAll(*f.Text, envelopeText(e.envelope)+"\n"+bodyText(e.raw))))
		case e.envelope != nil && containsAll(*f.Text, envelopeText(e.envelope)):
		default:
			add(unknown)
		}
	}
	if f.Body != nil {
		if e.raw == nil {
			add(unknown)
		} else {
			add(verdictOf(containsAll(*f.Body, bodyText(e.raw))))
		}
	}
	if f.Header != nil {
		if e.raw == nil {
			add(unknown)
		} else {
			values := e.raw.Header.All(f.Header[0])
			add(verdictOf(slices.ContainsFunc(values, func(v string) bool {
				return len(f.Header) == 1 || strings.Contains(fold(message.Text(v)), fold(f.Header[1]))
			})))
		}
	}
	return result
}

func fold(s string) string { return strings.ToLower(s) }

// searchTerms splits what someone types into a search field into words, and
// phrases in quotes.
func searchTerms(s string) []string {
	var terms []string
	for s = strings.TrimSpace(fold(s)); s != ""; s = strings.TrimSpace(s) {
		if phrase, rest, ok := quotedPhrase(s); ok {
			if phrase = strings.Join(strings.Fields(phrase), " "); phrase != "" {
				terms = append(terms, phrase)
			}
			s = rest
			continue
		}
		end := strings.IndexFunc(s, unicode.IsSpace)
		if end < 0 {
			end = len(s)
		}
		terms = append(terms, s[:end])
		s = s[end:]
	}
	return terms
}

// quotedPhrase returns the phrase that s begins with, in single or double quotes.
// A backslash stands before a quote or a backslash in it.
func quotedPhrase(s string) (phrase, rest string, ok bool) {
	if s[0] != '"' && s[0] != '\'' {
		return "", "", false
	}
	var text strings.Builder
	for i := 1; i < len(s); i++ {
		switch {
		case s[i] == s[0]:
			return text.String(), s[i+1:], true
		case s[i] == '\\' && i+1 < len(s) && strings.IndexByte(`'"\`, s[i+1]) >= 0:
			i++
		}
		text.WriteByte(s[i])
	}
	return "", "", false
}

// containsAll reports whether text has all words of a search.
func containsAll(search, text string) bool {
	text = strings.Join(strings.Fields(fold(text)), " ")
	for _, term := range searchTerms(search) {
		if !strings.Contains(text, term) {
			return false
		}
	}
	return true
}

func addressText(addresses []store.Address) string {
	var text strings.Builder
	for _, a := range addresses {
		fmt.Fprintf(&text, "%s <%s>, ", a.Name, a.Email)
	}
	return text.String()
}

func envelopeText(e *store.Envelope) string {
	return e.Subject + "\n" + addressText(slices.Concat(e.From, e.To, e.CC, e.BCC))
}

func bodyText(m *message.Part) string {
	var text strings.Builder
	m.Walk(func(p *message.Part) {
		if strings.HasPrefix(p.Type, "text/") {
			text.WriteString(p.PlainText())
			text.WriteByte('\n')
		}
	})
	return text.String()
}

// newEmailSearch checks a filter and a sort order.
func newEmailSearch(filter *filterNode[emailFilter], sort []comparator) (*emailSearch, error) {
	s := &emailSearch{filter: filter, sort: sort}
	var bad error
	filter.walk(false, func(f *emailFilter, _ bool) {
		if f.Header != nil && len(f.Header) != 1 && len(f.Header) != 2 {
			bad = invalidArguments("filter: header has to be a name and maybe a text")
		}
		if f.AllInThread != nil || f.SomeInThread != nil || f.NoneInThread != nil {
			s.threads = make(map[store.ThreadID]*keywordCounts)
		}
	})
	for _, c := range sort {
		if !slices.Contains(emailSortProperties, c.Property) || c.Collation != "" {
			return nil, &methodError{Type: "unsupportedSort"}
		}
		if strings.HasSuffix(c.Property, "Keyword") {
			if c.Keyword == nil {
				return nil, invalidArguments("sort: %s needs a keyword", c.Property)
			}
			if c.Property != "hasKeyword" {
				s.threads = make(map[store.ThreadID]*keywordCounts)
			}
		}
	}
	return s, bad
}

// onlyMailbox returns the mailbox that all results are in, or "" if there may be
// several. Then the others don't have to be loaded.
func (s *emailSearch) onlyMailbox() store.MailboxID {
	if s.threads != nil || s.filter == nil {
		return ""
	}
	conditions := []*filterNode[emailFilter]{s.filter}
	if s.filter.operator == "AND" {
		conditions = s.filter.conditions
	}
	for _, c := range conditions {
		if c.operator == "" && c.condition.InMailbox != nil {
			return store.MailboxID(*c.condition.InMailbox)
		}
	}
	return ""
}

// run returns the results in order, and the state that they are at least as new
// as.
func (s *emailSearch) run(c *call) ([]*candidate, store.State, error) {
	emails, state, err := c.account.List(c.ctx, s.onlyMailbox())
	if err != nil {
		return nil, state, err
	}
	emails = shown(emails)
	if s.threads != nil {
		for _, e := range emails {
			t := s.threads[e.Thread]
			if t == nil {
				t = &keywordCounts{with: make(map[store.Keyword]int)}
				s.threads[e.Thread] = t
			}
			t.emails++
			for _, k := range e.Keywords {
				t.with[k]++
			}
		}
	}
	all := make([]*candidate, len(emails))
	for i, e := range emails {
		all[i] = &candidate{Email: e}
	}

	// Start with what is cheap, so that there is less to load.
	matches, open := s.sift(nil, all)
	if len(open) > 0 {
		if err := loadEnvelopes(c, open); err != nil {
			return nil, state, err
		}
		matches, open = s.sift(matches, open)
	}
	if len(open) > 0 {
		verdicts := make([]verdict, len(open))
		group, ctx := errgroup.WithContext(c.ctx)
		group.SetLimit(parallelReads)
		for i, e := range open {
			group.Go(func() error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := loadRaw(c, ctx, e); errors.Is(err, store.ErrNoEmail) || errors.Is(err, store.ErrNoBlob) {
					return nil // destroyed in the meantime
				} else if err != nil {
					return err
				}
				verdicts[i] = s.judge(e)
				e.raw = nil
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return nil, state, err
		}
		for i, e := range open {
			if verdicts[i] == yes {
				matches = append(matches, e)
			}
		}
	}
	return matches, state, s.order(c, matches)
}

func (s *emailSearch) judge(e *candidate) verdict {
	return s.filter.match(func(f *emailFilter) verdict { return s.match(f, e) })
}

// sift adds the matches to a list, and returns those that need more loaded.
func (s *emailSearch) sift(matches, emails []*candidate) (_, open []*candidate) {
	for _, e := range emails {
		switch s.judge(e) {
		case yes:
			matches = append(matches, e)
		case unknown:
			open = append(open, e)
		}
	}
	return matches, open
}

// loadEnvelopes loads the envelopes that are missing. One that is too large stays
// nil.
func loadEnvelopes(c *call, emails []*candidate) error {
	emails = slices.DeleteFunc(slices.Clone(emails), func(e *candidate) bool { return e.envelope != nil })
	for batch := range slices.Chunk(emails, loadBatch) {
		ids := make([]store.EmailID, len(batch))
		byID := make(map[store.EmailID]*candidate)
		for i, e := range batch {
			ids[i] = e.ID
			byID[e.ID] = e
		}
		loaded, _, err := c.account.Emails(c.ctx, ids)
		if err != nil {
			return err
		}
		for _, email := range loaded {
			if !email.Envelope.TooLarge {
				byID[email.ID].envelope = &email.Envelope
			}
		}
	}
	return nil
}

func loadRaw(c *call, ctx context.Context, e *candidate) error {
	reader := *c
	reader.ctx = ctx
	m, err := readEmail(&reader, e.Email)
	if err != nil {
		return err
	}
	e.raw = m.root
	if e.envelope == nil {
		e.envelope = new(store.ParseEnvelope(m.root))
	}
	return nil
}

// order sorts the matches. Without an order, the newest come first.
func (s *emailSearch) order(c *call, matches []*candidate) error {
	order := s.sort
	if len(order) == 0 {
		order = []comparator{{Property: "receivedAt", Ascending: new(false)}}
	}
	if slices.ContainsFunc(order, func(c comparator) bool {
		return slices.Contains([]string{"sentAt", "from", "to", "subject"}, c.Property)
	}) {
		if err := loadEnvelopes(c, matches); err != nil {
			return err
		}
		for _, e := range matches {
			if e.envelope == nil { // too large, or destroyed in the meantime
				if err := loadRaw(c, c.ctx, e); errors.Is(err, store.ErrNoEmail) || errors.Is(err, store.ErrNoBlob) {
					e.envelope = &store.Envelope{}
				} else if err != nil {
					return err
				}
				e.raw = nil
			}
		}
	}
	slices.SortFunc(matches, func(a, b *candidate) int {
		for _, c := range order {
			if order := s.compare(c, a, b); order != 0 {
				return order * c.direction()
			}
		}
		return cmp.Compare(b.Created, a.Created) // never the same
	})
	return nil
}

func (s *emailSearch) compare(c comparator, a, b *candidate) int {
	flag := func(has func(*candidate) bool) int {
		switch x, y := has(a), has(b); {
		case x == y:
			return 0
		case y:
			return -1
		}
		return 1
	}
	switch c.Property {
	case "receivedAt":
		return cmp.Or(a.ReceivedAt.Compare(b.ReceivedAt), cmp.Compare(a.Created, b.Created))
	case "sentAt":
		return sentAt(a).Compare(sentAt(b))
	case "size":
		return cmp.Compare(a.Size, b.Size)
	case "from":
		return cmp.Compare(firstAddress(a.envelope.From), firstAddress(b.envelope.From))
	case "to":
		return cmp.Compare(firstAddress(a.envelope.To), firstAddress(b.envelope.To))
	case "subject":
		return cmp.Compare(store.BaseSubject(a.envelope.Subject), store.BaseSubject(b.envelope.Subject))
	case "hasKeyword":
		return flag(func(e *candidate) bool { return slices.Contains(e.Keywords, lowerKeyword(*c.Keyword)) })
	case "someInThreadHaveKeyword":
		return flag(func(e *candidate) bool { return s.threads[e.Thread].with[lowerKeyword(*c.Keyword)] > 0 })
	}
	return flag(func(e *candidate) bool {
		t := s.threads[e.Thread]
		return t.with[lowerKeyword(*c.Keyword)] == t.emails
	})
}

// sentAt falls back to the time of arrival.
func sentAt(e *candidate) time.Time {
	if e.envelope.SentAt.IsZero() {
		return e.ReceivedAt
	}
	return e.envelope.SentAt
}

// firstAddress returns what to sort by: the name, or else the address.
func firstAddress(addresses []store.Address) string {
	if len(addresses) == 0 {
		return ""
	}
	return fold(cmp.Or(addresses[0].Name, addresses[0].Email))
}

// firstOfThreads leaves only the first email of each thread.
func firstOfThreads(emails []*candidate) []*candidate {
	seen := make(map[store.ThreadID]bool)
	return slices.DeleteFunc(emails, func(e *candidate) bool {
		if seen[e.Thread] {
			return true
		}
		seen[e.Thread] = true
		return false
	})
}

func (c *call) emailQuery(args struct {
	queryArgs
	CollapseThreads bool `json:"collapseThreads"`
}) (any, error) {
	filter, err := parseFilter[emailFilter](args.Filter, 0)
	if err != nil {
		return nil, err
	}
	search, err := newEmailSearch(filter, args.Sort)
	if err != nil {
		return nil, err
	}
	results, state, err := search.run(c)
	if err != nil {
		return nil, err
	}
	if args.CollapseThreads {
		results = firstOfThreads(results)
	}
	ids := make([]string, len(results))
	for i, e := range results {
		ids[i] = string(e.ID)
	}
	r, err := page(ids, args.queryArgs)
	r.AccountID, r.QueryState, r.CanChanges = c.id, stateString(state), true
	return struct {
		queryResponse
		CollapseThreads bool `json:"collapseThreads"`
	}{r, args.CollapseThreads}, err
}

// maxQueryChanges is how many changed emails to look at. With more, it is faster
// for the client to start again.
const maxQueryChanges = 5000

// emailQueryChanges runs the query again, and compares only the emails that could
// have moved. It takes all of those out of the client's list, and puts back the
// ones that are still there.
func (c *call) emailQueryChanges(args struct {
	queryChangesArgs
	CollapseThreads bool `json:"collapseThreads"`
}) (any, error) {
	filter, err := parseFilter[emailFilter](args.Filter, 0)
	if err != nil {
		return nil, err
	}
	search, err := newEmailSearch(filter, args.Sort)
	if err != nil {
		return nil, err
	}
	since, ok := parseState(args.Since)
	if !ok {
		return nil, errCannotCalculate
	}
	results, state, err := search.run(c)
	if err != nil {
		return nil, err
	}
	// Ask for the changes last. Any that the results don't have yet are then listed
	// too, and again next time.
	changed, err := c.account.ChangedEmails(c.ctx, since, maxQueryChanges)
	if errors.Is(err, store.ErrStateTooOld) {
		return nil, errCannotCalculate
	} else if err != nil {
		return nil, err
	}

	moved := make(map[string]bool)
	for id := range changed {
		moved[string(id)] = true
	}
	if args.CollapseThreads || search.threads != nil {
		// These emails affect the others in their threads.
		threads := make(map[store.ThreadID]bool)
		for _, thread := range changed {
			threads[thread] = true
		}
		for _, e := range results {
			if threads[e.Thread] {
				moved[string(e.ID)] = true
			}
		}
		// Some of them may have been in the client's list, but not be a result now.
		ids := make([]store.ThreadID, 0, len(threads))
		for id := range threads {
			ids = append(ids, id)
		}
		all, _, err := c.account.Threads(c.ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, emails := range all {
			for _, id := range emails {
				moved[string(id)] = true
			}
		}
	}
	if args.CollapseThreads {
		results = firstOfThreads(results)
	}
	r := queryChangesResponse{AccountID: c.id, Old: args.Since, New: stateString(state), Removed: sortedKeys(moved)}
	for i, e := range results {
		if moved[string(e.ID)] {
			r.Added = append(r.Added, addedItem{string(e.ID), i})
		}
	}
	if args.Max != nil && len(r.Removed)+len(r.Added) > *args.Max {
		return nil, &methodError{Type: "tooManyChanges"}
	}
	if args.CalculateTotal {
		r.Total = new(len(results))
	}
	return r, nil
}

// maxSnippet is the length of a snippet in bytes, which RFC 8621 limits to 255.
const maxSnippet = 255

func (c *call) snippetGet(args struct {
	accountArg
	Filter   jsontext.Value `json:"filter"`
	EmailIDs []string       `json:"emailIds"`
}) (any, error) {
	filter, err := parseFilter[emailFilter](args.Filter, 0)
	if err != nil {
		return nil, err
	}
	ids, err := uniqueIDs(args.EmailIDs)
	if err != nil {
		return nil, err
	}
	var inSubject, inBody []string
	filter.walk(false, func(f *emailFilter, negated bool) {
		if negated {
			return
		}
		for _, text := range []*string{f.Text, f.Subject} {
			if text != nil {
				inSubject = append(inSubject, searchTerms(*text)...)
			}
		}
		for _, text := range []*string{f.Text, f.Body} {
			if text != nil {
				inBody = append(inBody, searchTerms(*text)...)
			}
		}
	})
	wanted := make([]store.EmailID, len(ids))
	for i, id := range ids {
		wanted[i] = store.EmailID(id)
	}
	emails, _, err := c.emails(wanted)
	if err != nil {
		return nil, err
	}
	r := struct {
		AccountID store.AccountID `json:"accountId"`
		List      []object        `json:"list"`
		NotFound  []string        `json:"notFound"`
	}{AccountID: c.id, List: []object{}}
	found := make(map[string]bool)
	for _, email := range emails {
		found[string(email.ID)] = true
		o := object{"emailId": email.ID, "subject": nil, "preview": nil}
		if snippet, ok := highlight(email.Envelope.Subject, inSubject, 0); ok {
			o["subject"] = snippet
		}
		if len(inBody) > 0 {
			m, err := readEmail(c, email)
			if err != nil {
				return nil, err
			}
			if snippet, ok := highlight(bodyText(m.root), inBody, maxSnippet); ok {
				o["preview"] = snippet
			}
		}
		r.List = append(r.List, o)
	}
	for _, id := range ids {
		if !found[id] {
			r.NotFound = append(r.NotFound, id)
		}
	}
	return r, nil
}

// highlight returns the text around the first of some terms as HTML, with all of
// them marked. It returns false if there are none. A limit of 0 is no limit.
func highlight(text string, terms []string, limit int) (string, bool) {
	if len(terms) == 0 {
		return "", false
	}
	text = strings.Join(strings.Fields(text), " ")
	quoted := make([]string, len(terms))
	for i, term := range terms {
		quoted[i] = regexp.QuoteMeta(term)
	}
	found := regexp.MustCompile("(?i)"+strings.Join(quoted, "|")).FindAllStringIndex(text, -1)
	if found == nil {
		return "", false
	}
	pos := 0
	if limit != 0 {
		const before = 60
		if pos = max(0, found[0][0]-before); pos > 0 {
			// Start with a whole word, or at least a whole character.
			if i := strings.IndexByte(text[pos:found[0][0]], ' '); i >= 0 {
				pos += i + 1
			} else {
				pos = found[0][0]
			}
		}
	}
	var out strings.Builder
	for pos < len(text) {
		var piece string
		if len(found) > 0 && pos == found[0][0] {
			piece = "<mark>" + html.EscapeString(text[pos:found[0][1]]) + "</mark>"
			pos = found[0][1]
			found = found[1:]
		} else {
			_, size := utf8.DecodeRuneInString(text[pos:])
			piece = html.EscapeString(text[pos : pos+size])
			pos += size
		}
		if limit != 0 && out.Len()+len(piece) > limit {
			break
		}
		out.WriteString(piece)
	}
	return out.String(), true
}
