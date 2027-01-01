package jmapd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/m0wfo/plume/internal/store"
)

// call is one method call in a request.
type call struct {
	*Server
	user
	ctx context.Context
	// created has the IDs of the objects that the request has created, by the ID
	// that the client gave them.
	created map[string]string
	// implicit is another answer that the current method has to give, or nil.
	implicit *implicitCall
}

// implicitCall is a method that another one has called, as RFC 8620 section 5.4
// describes.
type implicitCall struct {
	name   string
	result any
	err    error
}

// methods are all methods apart from Core/echo.
var methods = map[string]struct {
	capability string
	run        func(*call, jsontext.Value) (any, error)
}{
	"Blob/copy":            {coreCapability, (*call).copyFromElsewhere},
	"Mailbox/get":          {mailCapability, method((*call).mailboxGet)},
	"Mailbox/changes":      {mailCapability, method((*call).mailboxChanges)},
	"Mailbox/query":        {mailCapability, method((*call).mailboxQuery)},
	"Mailbox/queryChanges": {mailCapability, method((*call).mailboxQueryChanges)},
	"Mailbox/set":          {mailCapability, method((*call).mailboxSet)},
	"Thread/get":           {mailCapability, method((*call).threadGet)},
	"Thread/changes":       {mailCapability, method((*call).threadChanges)},
	"Email/get":            {mailCapability, method((*call).emailGet)},
	"Email/changes":        {mailCapability, method((*call).emailChanges)},
	"Email/query":          {mailCapability, method((*call).emailQuery)},
	"Email/queryChanges":   {mailCapability, method((*call).emailQueryChanges)},
	"Email/set":            {mailCapability, method((*call).emailSet)},
	"Email/copy":           {mailCapability, (*call).copyFromElsewhere},
	"Email/import":         {mailCapability, method((*call).emailImport)},
	"Email/parse":          {mailCapability, method((*call).emailParse)},
	"SearchSnippet/get":    {mailCapability, method((*call).snippetGet)},

	"Identity/get":                 {submissionCapability, method((*call).identityGet)},
	"Identity/changes":             {submissionCapability, method((*call).identityChanges)},
	"Identity/set":                 {submissionCapability, method((*call).identitySet)},
	"EmailSubmission/get":          {submissionCapability, method((*call).submissionGet)},
	"EmailSubmission/changes":      {submissionCapability, method((*call).submissionChanges)},
	"EmailSubmission/query":        {submissionCapability, method((*call).submissionQuery)},
	"EmailSubmission/queryChanges": {submissionCapability, method((*call).submissionQueryChanges)},
	"EmailSubmission/set":          {submissionCapability, method((*call).submissionSet)},
}

// accountArg is an argument that every method has.
type accountArg struct {
	AccountID string `json:"accountId"`
}

func (a accountArg) account() string { return a.AccountID }

// method decodes the arguments for a method, and checks the account.
func method[Args interface{ account() string }](run func(*call, Args) (any, error)) func(*call, jsontext.Value) (any, error) {
	return func(c *call, raw jsontext.Value) (any, error) {
		var args Args
		if err := json.Unmarshal(raw, &args, json.RejectUnknownMembers(true)); err != nil {
			return nil, invalidArguments("%v", err)
		}
		switch args.account() {
		case string(c.id):
			return run(c, args)
		case "":
			return nil, invalidArguments("accountId is required")
		}
		return nil, &methodError{Type: "accountNotFound"}
	}
}

// copyFromElsewhere refuses to copy from another account, because every user has
// only one.
func (c *call) copyFromElsewhere(raw jsontext.Value) (any, error) {
	var args struct {
		AccountID string `json:"accountId"`
		From      string `json:"fromAccountId"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, invalidArguments("%v", err)
	}
	switch {
	case args.AccountID != string(c.id):
		return nil, &methodError{Type: "accountNotFound"}
	case args.From == args.AccountID:
		return nil, invalidArguments("fromAccountId has to be another account")
	}
	return nil, &methodError{Type: "fromAccountNotFound"}
}

// methodError is the answer to a method call that failed.
type methodError struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Arguments   []string `json:"arguments,omitempty"`
}

func (e *methodError) Error() string { return e.Type + ": " + e.Description }

func invalidArguments(format string, args ...any) error {
	return &methodError{Type: "invalidArguments", Description: fmt.Sprintf(format, args...)}
}

// invocation is a method call or its answer: a name, arguments and an ID.
type invocation struct {
	name string
	args jsontext.Value
	id   string
}

func (i *invocation) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	var parts []jsontext.Value
	if err := json.UnmarshalDecode(d, &parts); err != nil {
		return err
	}
	if len(parts) != 3 || parts[1].Kind() != '{' {
		return errors.New("a method call has to be a name, arguments and an ID")
	}
	i.args = parts[1]
	return errors.Join(json.Unmarshal(parts[0], &i.name), json.Unmarshal(parts[2], &i.id))
}

func (i invocation) MarshalJSONTo(e *jsontext.Encoder) error {
	return json.MarshalEncode(e, []any{i.name, i.args, i.id})
}

type request struct {
	Using      []string          `json:"using"`
	Calls      []invocation      `json:"methodCalls"`
	CreatedIDs map[string]string `json:"createdIds"`
}

type response struct {
	Responses    []invocation       `json:"methodResponses"`
	CreatedIDs   *map[string]string `json:"createdIds,omitzero"`
	SessionState string             `json:"sessionState"`
}

func requestProblem(kind, detail string) problem {
	return problem{Type: "urn:ietf:params:jmap:error:" + kind, Status: http.StatusBadRequest, Detail: detail}
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request, u user) {
	end, ok := s.begin(u.id, "request", maxConcurrentRequests)
	if !ok {
		writeProblem(w, limitProblem(http.StatusTooManyRequests, "maxConcurrentRequests"))
		return
	}
	defer end()

	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/json" {
		writeProblem(w, requestProblem("notJSON", "The Content-Type has to be application/json"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		writeProblem(w, limitProblem(http.StatusRequestEntityTooLarge, "maxSizeRequest"))
		return
	} else if err != nil {
		return // the client is gone
	}
	if !jsontext.Value(body).IsValid() {
		writeProblem(w, requestProblem("notJSON", "This is not valid JSON"))
		return
	}
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		writeProblem(w, requestProblem("notRequest", err.Error()))
		return
	}
	if req.Using == nil || req.Calls == nil {
		writeProblem(w, requestProblem("notRequest", "using and methodCalls are required"))
		return
	}
	for _, capability := range req.Using {
		if capability != coreCapability && capability != mailCapability && (capability != submissionCapability || s.options.Sender == nil) {
			writeProblem(w, requestProblem("unknownCapability", "This server doesn't have "+capability))
			return
		}
	}
	if len(req.Calls) > maxCalls {
		writeProblem(w, limitProblem(http.StatusBadRequest, "maxCallsInRequest"))
		return
	}

	c := &call{Server: s, user: u, ctx: r.Context(), created: make(map[string]string)}
	resp := response{Responses: []invocation{}, SessionState: s.sessionState()}
	if req.CreatedIDs != nil {
		c.created = req.CreatedIDs
		resp.CreatedIDs = &c.created
	}
	for _, in := range req.Calls {
		if c.ctx.Err() != nil {
			return
		}
		c.implicit = nil
		resp.Responses = append(resp.Responses, c.run(in, req.Using, resp.Responses))
		if c.implicit != nil {
			resp.Responses = append(resp.Responses, c.answer(c.implicit.name, in.id, c.implicit.result, c.implicit.err))
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// run answers one method call. Earlier has the answers to those before it.
func (c *call) run(in invocation, using []string, earlier []invocation) invocation {
	result, err := c.try(in, using, earlier)
	return c.answer(in.name, in.id, result, err)
}

func (c *call) answer(name, id string, result any, err error) invocation {
	out := invocation{name: name, id: id}
	if err == nil {
		out.args, err = json.Marshal(result, json.Deterministic(true))
	}
	if err != nil {
		var failure *methodError
		if !errors.As(err, &failure) {
			c.log.Error("a JMAP method failed", "method", name, "account", c.id, "err", err)
			failure = &methodError{Type: "serverFail", Description: "Try again later"}
		}
		out.name = "error"
		out.args, _ = json.Marshal(failure)
	}
	return out
}

func (c *call) try(in invocation, using []string, earlier []invocation) (any, error) {
	args, err := resolveReferences(in.args, earlier)
	if err != nil {
		return nil, err
	}
	if in.name == "Core/echo" && slices.Contains(using, coreCapability) {
		return args, nil
	}
	m, ok := methods[in.name]
	if !ok || !slices.Contains(using, m.capability) {
		return nil, &methodError{Type: "unknownMethod"}
	}
	return m.run(c, args)
}

// resolveReferences replaces arguments whose name starts with # by a part of an
// earlier answer, as RFC 8620 section 3.7 describes.
func resolveReferences(args jsontext.Value, earlier []invocation) (jsontext.Value, error) {
	var members map[string]jsontext.Value
	if err := json.Unmarshal(args, &members); err != nil {
		return nil, invalidArguments("%v", err)
	}
	found := false
	for _, key := range sortedKeys(members) {
		name, ok := strings.CutPrefix(key, "#")
		if !ok {
			continue
		}
		found = true
		if _, ok := members[name]; ok {
			return nil, invalidArguments("%s is there twice", name)
		}
		var ref struct {
			ResultOf string `json:"resultOf"`
			Name     string `json:"name"`
			Path     string `json:"path"`
		}
		if err := json.Unmarshal(members[key], &ref); err != nil {
			return nil, invalidArguments("%s: %v", key, err)
		}
		i := slices.IndexFunc(earlier, func(r invocation) bool { return r.id == ref.ResultOf })
		if i < 0 || earlier[i].name != ref.Name {
			return nil, &methodError{Type: "invalidResultReference", Description: key + " refers to an answer that isn't there"}
		}
		var from any
		if err := json.Unmarshal(earlier[i].args, &from); err != nil {
			return nil, err
		}
		value, ok := follow(from, ref.Path)
		if !ok {
			return nil, &methodError{Type: "invalidResultReference", Description: key + " has a path that leads nowhere"}
		}
		resolved, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		members[name] = resolved
		delete(members, key)
	}
	if !found {
		return args, nil
	}
	return json.Marshal(members, json.Deterministic(true))
}

// follow evaluates a JSON Pointer in which * stands for every item of an array.
func follow(v any, path string) (any, bool) {
	if path == "" {
		return v, true
	}
	rest, ok := strings.CutPrefix(path, "/")
	if !ok {
		return nil, false
	}
	token, rest, more := strings.Cut(rest, "/")
	if more {
		rest = "/" + rest
	}
	switch v := v.(type) {
	case map[string]any:
		item, ok := v[unescapePointer(token)]
		if !ok {
			return nil, false
		}
		return follow(item, rest)
	case []any:
		if token == "*" {
			all := []any{}
			for _, item := range v {
				result, ok := follow(item, rest)
				if !ok {
					return nil, false
				}
				if list, ok := result.([]any); ok {
					all = append(all, list...)
				} else {
					all = append(all, result)
				}
			}
			return all, true
		}
		i, err := strconv.Atoi(token)
		if err != nil || i < 0 || i >= len(v) || token != strconv.Itoa(i) {
			return nil, false
		}
		return follow(v[i], rest)
	}
	return nil, false
}

func unescapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~")
}

// realID returns an ID that may refer to an object that was created in the same
// request.
func (c *call) realID(id string) string {
	if name, ok := strings.CutPrefix(id, "#"); ok {
		if real, ok := c.created[name]; ok {
			return real
		}
	}
	return id
}

// The types below are the standard methods of RFC 8620 section 5.

type getArgs struct {
	accountArg
	IDs        *[]string `json:"ids"`
	Properties *[]string `json:"properties"`
}

type getResponse struct {
	AccountID store.AccountID `json:"accountId"`
	State     string          `json:"state"`
	List      []object        `json:"list"`
	NotFound  []string        `json:"notFound"`
}

// uniqueIDs returns what to get, or an error if it is too much.
func uniqueIDs(ids []string) ([]string, error) {
	if len(ids) > maxObjects {
		return nil, &methodError{Type: "requestTooLarge"}
	}
	var unique []string
	seen := make(map[string]bool)
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	return unique, nil
}

// pick returns only some properties of an object, and always the ID.
func pick(o object, properties *[]string) (object, error) {
	if properties == nil {
		return o, nil
	}
	picked := object{"id": o["id"]}
	for _, name := range *properties {
		value, ok := o[name]
		if !ok {
			return nil, invalidArguments("there is no property %s", name)
		}
		picked[name] = value
	}
	return picked, nil
}

type changesArgs struct {
	accountArg
	Since string `json:"sinceState"`
	Max   *int   `json:"maxChanges"`
}

type changesResponse[ID ~string] struct {
	AccountID store.AccountID `json:"accountId"`
	Old       string          `json:"oldState"`
	New       string          `json:"newState"`
	More      bool            `json:"hasMoreChanges"`
	Created   []ID            `json:"created"`
	Updated   []ID            `json:"updated"`
	Destroyed []ID            `json:"destroyed"`
}

var errCannotCalculate = &methodError{Type: "cannotCalculateChanges"}

// maxChanges is how many changes to return at once if the client doesn't say.
const maxChanges = 500

// listChanges answers a /changes method with what load finds.
func listChanges[ID ~string](c *call, args changesArgs, load func(context.Context, store.State, int) (store.Changes[ID], error)) (store.Changes[ID], changesResponse[ID], error) {
	limit := maxChanges
	if args.Max != nil {
		if *args.Max <= 0 {
			return store.Changes[ID]{}, changesResponse[ID]{}, invalidArguments("maxChanges has to be positive")
		}
		limit = min(limit, *args.Max)
	}
	since, ok := parseState(args.Since)
	if !ok {
		return store.Changes[ID]{}, changesResponse[ID]{}, errCannotCalculate
	}
	changes, err := load(c.ctx, since, limit)
	if errors.Is(err, store.ErrStateTooOld) {
		err = errCannotCalculate
	}
	return changes, changesResponse[ID]{
		AccountID: c.id,
		Old:       args.Since,
		New:       stateString(changes.New),
		More:      changes.More,
		Created:   changes.Created,
		Updated:   changes.Updated,
		Destroyed: changes.Destroyed,
	}, err
}

type setArgs struct {
	accountArg
	IfInState *string                              `json:"ifInState"`
	Create    map[string]jsontext.Value            `json:"create"`
	Update    map[string]map[string]jsontext.Value `json:"update"`
	Destroy   []string                             `json:"destroy"`
}

type setResponse struct {
	AccountID    store.AccountID      `json:"accountId"`
	Old          string               `json:"oldState"`
	New          string               `json:"newState"`
	Created      map[string]object    `json:"created"`
	Updated      map[string]any       `json:"updated"`
	Destroyed    []string             `json:"destroyed"`
	NotCreated   map[string]*setError `json:"notCreated"`
	NotUpdated   map[string]*setError `json:"notUpdated"`
	NotDestroyed map[string]*setError `json:"notDestroyed"`
}

// setError says why one object could not be changed.
type setError struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Properties  []string `json:"properties,omitempty"`
	NotFound    []string `json:"notFound,omitempty"` // blobs

	// For submissions.
	MaxRecipients     int      `json:"maxRecipients,omitzero"`
	InvalidRecipients []string `json:"invalidRecipients,omitempty"`
	MaxSize           int      `json:"maxSize,omitzero"`
}

func (e *setError) Error() string { return e.Type + ": " + e.Description }

func invalidProperty(name, format string, args ...any) *setError {
	return &setError{Type: "invalidProperties", Properties: []string{name}, Description: fmt.Sprintf(format, args...)}
}

// beginSet checks what all /set methods have in common. Someone else may still
// change the account between this and the first change.
func (c *call) beginSet(ifInState *string, objects int) (setResponse, error) {
	if objects > maxObjects {
		return setResponse{}, &methodError{Type: "requestTooLarge"}
	}
	state, err := c.account.State(c.ctx)
	if err != nil {
		return setResponse{}, err
	}
	old := stateString(state)
	if ifInState != nil && *ifInState != old {
		return setResponse{}, &methodError{Type: "stateMismatch"}
	}
	return setResponse{
		AccountID:    c.id,
		Old:          old,
		Created:      make(map[string]object),
		Updated:      make(map[string]any),
		NotCreated:   make(map[string]*setError),
		NotUpdated:   make(map[string]*setError),
		NotDestroyed: make(map[string]*setError),
	}, nil
}

func (c *call) endSet(r *setResponse) error {
	state, err := c.account.State(c.ctx)
	r.New = stateString(state)
	return err
}

// setFailure turns an error of the store into one about an object.
func (c *call) setFailure(err error) *setError {
	var failure *setError
	switch {
	case errors.As(err, &failure):
		return failure
	case errors.Is(err, store.ErrNoEmail), errors.Is(err, store.ErrNoMailbox):
		return &setError{Type: "notFound"}
	case errors.Is(err, store.ErrAccountFull):
		return &setError{Type: "overQuota"}
	}
	c.log.Error("a JMAP change failed", "account", c.id, "err", err)
	return &setError{Type: "serverFail", Description: "Try again later"}
}

type queryArgs struct {
	accountArg
	Filter         jsontext.Value `json:"filter"`
	Sort           []comparator   `json:"sort"`
	Position       int            `json:"position"`
	Anchor         *string        `json:"anchor"`
	AnchorOffset   int            `json:"anchorOffset"`
	Limit          *int           `json:"limit"`
	CalculateTotal bool           `json:"calculateTotal"`
}

type comparator struct {
	Property  string  `json:"property"`
	Ascending *bool   `json:"isAscending"`
	Collation string  `json:"collation"`
	Keyword   *string `json:"keyword"` // only for emails
}

// direction returns 1 or -1.
func (c comparator) direction() int {
	if c.Ascending != nil && !*c.Ascending {
		return -1
	}
	return 1
}

type queryResponse struct {
	AccountID  store.AccountID `json:"accountId"`
	QueryState string          `json:"queryState"`
	CanChanges bool            `json:"canCalculateChanges"`
	Position   int             `json:"position"`
	IDs        []string        `json:"ids"`
	Total      *int            `json:"total,omitzero"`
}

// page returns the part of the results that a query asks for.
func page(ids []string, args queryArgs) (queryResponse, error) {
	position := args.Position
	if args.Anchor != nil {
		i := slices.Index(ids, *args.Anchor)
		if i < 0 {
			return queryResponse{}, &methodError{Type: "anchorNotFound"}
		}
		position = max(0, i+args.AnchorOffset)
	} else if position < 0 {
		position = max(0, len(ids)+position)
	}
	var r queryResponse
	if args.CalculateTotal {
		r.Total = new(len(ids))
	}
	r.Position = position
	ids = ids[min(position, len(ids)):]
	if args.Limit != nil {
		if *args.Limit < 0 {
			return queryResponse{}, invalidArguments("limit can't be negative")
		}
		ids = ids[:min(*args.Limit, len(ids))]
	}
	r.IDs = ids
	return r, nil
}

// filterNode is a condition, or several of them with an operator.
type filterNode[Condition any] struct {
	operator   string // AND, OR, NOT, or empty for a condition
	conditions []*filterNode[Condition]
	condition  Condition
}

const maxFilterDepth = 20

// parseFilter returns nil if there is no filter.
func parseFilter[Condition any](raw jsontext.Value, depth int) (*filterNode[Condition], error) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return nil, nil
	}
	if depth > maxFilterDepth {
		return nil, &methodError{Type: "unsupportedFilter", Description: "it is nested too deep"}
	}
	var members map[string]jsontext.Value
	if err := json.Unmarshal(raw, &members); err != nil {
		return nil, invalidArguments("filter: %v", err)
	}
	node := &filterNode[Condition]{}
	if _, ok := members["operator"]; !ok {
		if err := json.Unmarshal(raw, &node.condition, json.RejectUnknownMembers(true)); err != nil {
			return nil, &methodError{Type: "unsupportedFilter", Description: err.Error()}
		}
		return node, nil
	}
	var operator struct {
		Operator   string           `json:"operator"`
		Conditions []jsontext.Value `json:"conditions"`
	}
	if err := json.Unmarshal(raw, &operator, json.RejectUnknownMembers(true)); err != nil {
		return nil, invalidArguments("filter: %v", err)
	}
	node.operator = operator.Operator
	if !slices.Contains([]string{"AND", "OR", "NOT"}, node.operator) {
		return nil, invalidArguments("filter: there is no operator %s", node.operator)
	}
	for _, raw := range operator.Conditions {
		child, err := parseFilter[Condition](raw, depth+1)
		if err != nil {
			return nil, err
		} else if child == nil {
			return nil, invalidArguments("filter: a condition is null")
		}
		node.conditions = append(node.conditions, child)
	}
	return node, nil
}

// walk calls fn with every condition. Negated is set for those under a NOT.
func (n *filterNode[Condition]) walk(negated bool, fn func(c *Condition, negated bool)) {
	if n == nil {
		return
	}
	if n.operator == "" {
		fn(&n.condition, negated)
	}
	for _, child := range n.conditions {
		child.walk(negated || n.operator == "NOT", fn)
	}
}

// verdict says whether something matches. It is unknown until more is loaded.
type verdict int

const (
	no verdict = iota
	unknown
	yes
)

func verdictOf(ok bool) verdict {
	if ok {
		return yes
	}
	return no
}

// match evaluates a filter. A nil filter matches everything.
func (n *filterNode[Condition]) match(condition func(*Condition) verdict) verdict {
	if n == nil {
		return yes
	}
	if n.operator == "" {
		return condition(&n.condition)
	}
	lowest, highest := yes, no
	for _, child := range n.conditions {
		v := child.match(condition)
		lowest, highest = min(lowest, v), max(highest, v)
	}
	switch n.operator {
	case "AND":
		return lowest
	case "OR":
		return highest
	}
	return yes - highest // NOT means none of them
}

type queryChangesArgs struct {
	accountArg
	Filter         jsontext.Value `json:"filter"`
	Sort           []comparator   `json:"sort"`
	Since          string         `json:"sinceQueryState"`
	Max            *int           `json:"maxChanges"`
	UpToID         *string        `json:"upToId"` // only helps to return less
	CalculateTotal bool           `json:"calculateTotal"`
}

type queryChangesResponse struct {
	AccountID store.AccountID `json:"accountId"`
	Old       string          `json:"oldQueryState"`
	New       string          `json:"newQueryState"`
	Total     *int            `json:"total,omitzero"`
	Removed   []string        `json:"removed"`
	Added     []addedItem     `json:"added"`
}

type addedItem struct {
	ID    string `json:"id"`
	Index int    `json:"index"`
}
