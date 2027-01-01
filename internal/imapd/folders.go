package imapd

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/m0wfo/plume/internal/store"
)

const (
	inbox     = "INBOX"
	delimiter = "/"
	// maxDepth limits how many folders one CREATE or RENAME can make.
	maxDepth = 20
)

// specialUse has the attributes of RFC 6154 that tell mail apps what a folder is
// for.
var specialUse = map[store.Role]imap.MailboxAttr{
	store.Drafts:  imap.MailboxAttrDrafts,
	store.Sent:    imap.MailboxAttrSent,
	store.Archive: imap.MailboxAttrArchive,
	store.Junk:    imap.MailboxAttrJunk,
	store.Trash:   imap.MailboxAttrTrash,
}

// folder is a mailbox with its IMAP name, such as "Work/Invoices".
type folder struct {
	store.Mailbox
	path string
}

// folders returns all folders, sorted by path.
func (s *session) folders() ([]folder, error) {
	mailboxes, _, err := s.account.Mailboxes(s.ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[store.MailboxID]store.Mailbox, len(mailboxes))
	for _, m := range mailboxes {
		byID[m.ID] = m
	}
	var list []folder
	for _, m := range mailboxes {
		path, parent := m.Name, m.ParentID
		// If mailboxes are moved while they are being read, a parent can be missing or
		// the parents can seem to form a circle. Leave those out.
		for steps := 0; parent != "" && steps < len(mailboxes); steps++ {
			p, ok := byID[parent]
			if !ok {
				break
			}
			path, parent = p.Name+delimiter+path, p.ParentID
		}
		if parent == "" {
			list = append(list, folder{m, path})
		}
	}
	slices.SortFunc(list, func(a, b folder) int { return strings.Compare(a.path, b.path) })
	return list, nil
}

// canonical returns a path as folders has it. IMAP ignores the case of INBOX.
func canonical(path string) string {
	if first, _, _ := strings.Cut(path, delimiter); strings.EqualFold(first, inbox) {
		return inbox + path[len(first):]
	}
	return path
}

// find returns the folder with a path, or store.ErrNoMailbox.
func (s *session) find(path string) (folder, error) {
	list, err := s.folders()
	if err != nil {
		return folder{}, err
	}
	path = canonical(path)
	for _, f := range list {
		if f.path == path {
			return f, nil
		}
	}
	return folder{}, store.ErrNoMailbox
}

// target finds the folder to put messages in.
func (s *session) target(path string) (folder, error) {
	f, err := s.find(path)
	if errors.Is(err, store.ErrNoMailbox) {
		return f, errTryCreate
	}
	return f, imapError(err)
}

func (s *session) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	if len(patterns) == 0 { // the client is asking for the delimiter
		return w.WriteList(&imap.ListData{Attrs: []imap.MailboxAttr{imap.MailboxAttrNoSelect}, Delim: rune(delimiter[0])})
	}
	list, err := s.folders()
	if err != nil {
		return err
	}
	matched := make([]bool, len(list))
	for _, pattern := range patterns {
		match, err := matchPattern(ref + pattern)
		if err != nil {
			return err
		}
		for i, f := range list {
			matched[i] = matched[i] || match(f.path)
		}
	}

	for i, f := range list {
		if !matched[i] {
			continue
		}
		var hasChildren, subscribedBelow, hiddenBelow bool
		for j, other := range list {
			if strings.HasPrefix(other.path, f.path+delimiter) {
				hasChildren = true
				if selected(other, options) {
					subscribedBelow = true
					hiddenBelow = hiddenBelow || !matched[j]
				}
			}
		}
		// With RECURSIVEMATCH, a folder also stands for those below it that are
		// selected, but not listed because the pattern doesn't match them.
		if !selected(f, options) && !(options.SelectRecursiveMatch && hiddenBelow) {
			continue
		}

		data := &imap.ListData{Mailbox: f.path, Delim: rune(delimiter[0])}
		if hasChildren {
			data.Attrs = append(data.Attrs, imap.MailboxAttrHasChildren)
		} else {
			data.Attrs = append(data.Attrs, imap.MailboxAttrHasNoChildren)
		}
		if f.IsSubscribed && (options.SelectSubscribed || options.ReturnSubscribed) {
			data.Attrs = append(data.Attrs, imap.MailboxAttrSubscribed)
		}
		if use, ok := specialUse[f.Role]; ok {
			data.Attrs = append(data.Attrs, use)
		}
		if options.SelectRecursiveMatch && subscribedBelow {
			data.ChildInfo = &imap.ListDataChildInfo{Subscribed: true}
		}
		if options.ReturnStatus != nil {
			data.Status, err = s.status(f, options.ReturnStatus)
			if errors.Is(err, store.ErrNoMailbox) {
				continue // deleted just now
			} else if err != nil {
				return err
			}
		}
		if err := w.WriteList(data); err != nil {
			return err
		}
	}
	return nil
}

func selected(f folder, options *imap.ListOptions) bool {
	return (!options.SelectSubscribed || f.IsSubscribed) && (!options.SelectSpecialUse || specialUse[f.Role] != "")
}

// matchPattern returns a function that matches paths with a LIST pattern. The library
// has one too, but a pattern with many wildcards could keep it busy for years.
func matchPattern(pattern string) (func(path string) bool, error) {
	pattern = regexp.QuoteMeta(canonical(strings.TrimPrefix(pattern, delimiter)))
	re, err := regexp.Compile(`(?s)^` + strings.NewReplacer(`\*`, `.*`, `%`, `[^/]*`).Replace(pattern) + `$`)
	if err != nil { // too long, or not UTF-8
		return nil, errBadName
	}
	return re.MatchString, nil
}

func (s *session) Status(path string, options *imap.StatusOptions) (*imap.StatusData, error) {
	f, err := s.find(path)
	if err != nil {
		return nil, imapError(err)
	}
	data, err := s.status(f, options)
	return data, imapError(err)
}

func (s *session) status(f folder, options *imap.StatusOptions) (*imap.StatusData, error) {
	var (
		count                   = uint32(f.Counts.Emails + f.Counts.Deleted)
		uidNext                 = f.UIDNext
		recent, unseen, deleted uint32
		size, deletedSize       int64
	)
	// The counts of the store aren't enough for these. IMAP also counts a draft as
	// unseen.
	if options.NumUnseen || options.NumDeleted || options.Size || options.DeletedStorage {
		index, _, err := s.account.Index(s.ctx, f.ID)
		if err != nil {
			return nil, err
		}
		// This may be newer than f.
		count, uidNext = uint32(len(index)), max(uidNext, afterLast(index))
		for _, msg := range index {
			size += msg.Size
			if !hasFlag(msg, imap.FlagSeen) {
				unseen++
			}
			if msg.Deleted {
				deleted++
				deletedSize += msg.Size
			}
		}
	}
	return &imap.StatusData{
		Mailbox:        f.path,
		NumMessages:    &count,
		NumRecent:      &recent,
		NumUnseen:      &unseen,
		NumDeleted:     &deleted,
		Size:           &size,
		DeletedStorage: &deletedSize,
		AppendLimit:    &s.maxMessageBytes,
		UIDNext:        imap.UID(uidNext),
		UIDValidity:    f.UIDValidity,
	}, nil
}

func (s *session) Namespace() (*imap.NamespaceData, error) {
	return &imap.NamespaceData{Personal: []imap.NamespaceDescriptor{{Delim: rune(delimiter[0])}}}, nil
}

func (s *session) Create(path string, options *imap.CreateOptions) error {
	var role store.Role
	for r, use := range specialUse {
		if len(options.SpecialUse) == 1 && strings.EqualFold(string(options.SpecialUse[0]), string(use)) {
			role = r
		}
	}
	if len(options.SpecialUse) > 0 && role == "" {
		return errUseAttr
	}
	// A "/" at the end says that the client will create folders in it.
	_, err := s.create(strings.TrimSuffix(path, delimiter), role)
	return imapError(err)
}

// create creates a folder, and those above it if they are missing.
func (s *session) create(path string, role store.Role) (store.Mailbox, error) {
	list, err := s.folders()
	if err != nil {
		return store.Mailbox{}, err
	}
	if role != "" && slices.ContainsFunc(list, func(f folder) bool { return f.Role == role }) {
		return store.Mailbox{}, errUseAttr
	}
	parent, name, err := s.prepare(path, list)
	if err != nil {
		return store.Mailbox{}, err
	}
	return s.account.CreateMailbox(s.ctx, store.NewMailbox{Name: name, ParentID: parent, Role: role})
}

// prepare gets ready for a folder with a new path. It returns the name for the
// folder and the ID of its parent, after creating the ones above it that are
// missing.
func (s *session) prepare(path string, list []folder) (parent store.MailboxID, name string, err error) {
	path = canonical(path)
	existing := make(map[string]store.MailboxID, len(list))
	for _, f := range list {
		existing[f.path] = f.ID
	}
	if _, ok := existing[path]; ok {
		return "", "", store.ErrMailboxExists
	}
	// Check all names first, so that a bad one doesn't leave others behind.
	names := strings.Split(path, delimiter)
	if len(names) > maxDepth {
		return "", "", errBadName
	}
	for _, name := range names {
		if err := store.CheckMailboxName(name); err != nil {
			return "", "", err
		}
	}

	last := len(names) - 1
	for i, name := range names[:last] {
		id, ok := existing[strings.Join(names[:i+1], delimiter)]
		if !ok {
			m, err := s.account.CreateMailbox(s.ctx, store.NewMailbox{Name: name, ParentID: parent})
			if err != nil {
				return "", "", err
			}
			id = m.ID
		}
		parent = id
	}
	return parent, names[last], nil
}

func (s *session) Delete(path string) error {
	f, err := s.find(path)
	if err == nil {
		err = s.account.DestroyMailbox(s.ctx, f.ID, true)
	}
	return imapError(err)
}

func (s *session) Rename(path, newPath string, _ *imap.RenameOptions) error {
	return imapError(s.rename(path, canonical(strings.TrimSuffix(newPath, delimiter))))
}

func (s *session) rename(path, newPath string) error {
	f, err := s.find(path)
	if err != nil {
		return err
	}
	if f.Role == store.Inbox {
		return s.emptyInbox(f, newPath)
	}
	if strings.HasPrefix(newPath, f.path+delimiter) {
		return store.ErrMailboxParent // before prepare creates anything in there
	}
	list, err := s.folders()
	if err != nil {
		return err
	}
	parent, name, err := s.prepare(newPath, list)
	if err != nil {
		return err
	}
	// The folders inside move along, because they only know their parent.
	_, err = s.account.UpdateMailbox(s.ctx, f.ID, store.MailboxUpdate{Name: &name, ParentID: &parent})
	return err
}

// emptyInbox does what IMAP requires if INBOX is renamed: its messages go to a new
// folder, while INBOX itself and the folders in it stay.
func (s *session) emptyInbox(f folder, newPath string) error {
	to, err := s.create(newPath, "")
	if err != nil {
		return err
	}
	index, _, err := s.account.Index(s.ctx, f.ID)
	if err != nil {
		return err
	}
	updates := make([]store.EmailUpdate, len(index))
	for i, msg := range index {
		updates[i] = store.EmailUpdate{
			ID:         msg.ID,
			IfPlaced:   store.Placement{Mailbox: f.ID, UID: msg.UID},
			RemoveFrom: []store.MailboxID{f.ID},
			AddTo:      []store.MailboxID{to.ID},
			SetDeleted: map[store.MailboxID]bool{to.ID: msg.Deleted},
		}
	}
	return firstError(s.account.Update(s.ctx, updates))
}

func (s *session) Subscribe(path string) error { return s.setSubscribed(path, true) }

func (s *session) Unsubscribe(path string) error { return s.setSubscribed(path, false) }

func (s *session) setSubscribed(path string, subscribed bool) error {
	f, err := s.find(path)
	if err == nil {
		_, err = s.account.UpdateMailbox(s.ctx, f.ID, store.MailboxUpdate{IsSubscribed: &subscribed})
	}
	return imapError(err)
}
