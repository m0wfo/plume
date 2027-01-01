package jmapd

import "github.com/m0wfo/plume/internal/store"

func (c *call) threadGet(args getArgs) (any, error) {
	if args.IDs == nil {
		return nil, &methodError{Type: "requestTooLarge", Description: "ids is required"}
	}
	wanted, err := uniqueIDs(*args.IDs)
	if err != nil {
		return nil, err
	}
	ids := make([]store.ThreadID, len(wanted))
	for i, id := range wanted {
		ids[i] = store.ThreadID(id)
	}
	threads, state, err := c.account.Threads(c.ctx, ids)
	if err != nil {
		return nil, err
	}
	r := getResponse{AccountID: c.id, State: stateString(state)}
	for _, id := range ids {
		emails, ok := threads[id]
		if !ok {
			r.NotFound = append(r.NotFound, string(id))
			continue
		}
		o, err := pick(object{"id": id, "emailIds": emails}, args.Properties)
		if err != nil {
			return nil, err
		}
		r.List = append(r.List, o)
	}
	return r, nil
}

func (c *call) threadChanges(args changesArgs) (any, error) {
	_, r, err := listChanges(c, args, c.account.ThreadChanges)
	return r, err
}
