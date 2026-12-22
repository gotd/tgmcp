package main

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-faster/errors"
	"go.uber.org/zap"

	"github.com/gotd/td/tg"
)

// scopeRefreshInterval is how often the folder is refetched. Folder edits
// arrive as updates, but those carry no pts: one made while the process was
// disconnected is never replayed, so nothing but a refetch would notice it.
const scopeRefreshInterval = 5 * time.Minute

// scopeSelfKey stands for Saved Messages, which a folder lists as
// inputPeerSelf rather than by the account's own user ID.
const scopeSelfKey = "self"

// dialogFiltersAPI is the one call the scope needs, so that tests can answer
// it without a Telegram connection.
type dialogFiltersAPI interface {
	MessagesGetDialogFilters(ctx context.Context) (*tg.MessagesDialogFilters, error)
}

// folderScope confines the tools to the chats of one or more Telegram
// folders, for reading and writing alike. A chat is in scope when any of the
// folders lists it.
//
// A nil scope confines nothing: that is the server with TG_FOLDER unset. A
// scope that exists but could not be loaded allows nothing, and a folder that
// could not be loaded contributes nothing, so a missing folder or a failed
// request never widens access.
//
// Only folders that list their chats are accepted. One that includes a whole
// category, such as "all groups", admits every chat that later falls into it,
// which makes it a moving boundary rather than a list somebody chose.
//
// The check is made by this server, not by Telegram: the session keeps the
// account's full rights, and the scope holds only because no tool resolves a
// chat around it.
type folderScope struct {
	lg *zap.Logger

	mu     sync.RWMutex
	selfID int64
	// folders has one entry per configured name, in the configured order.
	folders []scopeFolder
}

// scopeFolder is one configured folder and what it resolved to.
type scopeFolder struct {
	// want is the configured name: a title or a numeric ID.
	want  string
	id    int
	title string
	// keys holds the dialog keys of the folder's chats. Nil while the folder
	// is closed.
	keys map[string]struct{}
}

// name is how the folder is called in errors and logs.
func (f scopeFolder) name() string {
	if f.title != "" {
		return f.title
	}

	return f.want
}

// newFolderScope returns the scope for the folders named in list, a
// comma-separated list of titles or numeric IDs. Blank entries and repeats
// are dropped; a list with nothing left returns nil, which confines nothing.
//
// A title that itself contains a comma cannot be written here; name such a
// folder by its ID.
func newFolderScope(list string, lg *zap.Logger) *folderScope {
	var folders []scopeFolder
	seen := map[string]struct{}{}
	for want := range strings.SplitSeq(list, ",") {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		if _, ok := seen[strings.ToLower(want)]; ok {
			continue
		}
		seen[strings.ToLower(want)] = struct{}{}

		folders = append(folders, scopeFolder{want: want})
	}
	if len(folders) == 0 {
		return nil
	}

	return &folderScope{lg: lg, folders: folders}
}

// setSelf records the signed-in account, so that Saved Messages matches
// whether it is addressed as "me" or by the account's own ID.
func (f *folderScope) setSelf(id int64) {
	if f == nil {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.selfID = id
}

// label names the configured folders in errors and logs.
func (f *folderScope) label() string {
	f.mu.RLock()
	defer f.mu.RUnlock()

	names := make([]string, 0, len(f.folders))
	for _, folder := range f.folders {
		names = append(names, strconv.Quote(folder.name()))
	}

	return strings.Join(names, ", ")
}

// allowsKey reports whether the dialog stored under key is in any folder.
func (f *folderScope) allowsKey(key string) bool {
	if f == nil {
		return true
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	// Saved Messages goes by two keys, and a folder may list it under either.
	alt := ""
	if own := dialogKeyParts("user", f.selfID); f.selfID != 0 {
		switch key {
		case scopeSelfKey:
			alt = own
		case own:
			alt = scopeSelfKey
		}
	}

	for _, folder := range f.folders {
		if _, ok := folder.keys[key]; ok {
			return true
		}
		if _, ok := folder.keys[alt]; ok && alt != "" {
			return true
		}
	}

	return false
}

// allowsInput reports whether an input peer is in scope.
func (f *folderScope) allowsInput(p tg.InputPeerClass) bool {
	if f == nil {
		return true
	}

	key, ok := scopeKey(p)

	return ok && f.allowsKey(key)
}

// allowsPeer reports whether a peer is in scope.
func (f *folderScope) allowsPeer(p tg.PeerClass) bool {
	if f == nil {
		return true
	}

	key, ok := peerKey(p)

	return ok && f.allowsKey(key)
}

// allowsDialog reports whether a cached dialog is in scope.
func (f *folderScope) allowsDialog(ch UnreadChannel) bool {
	if f == nil {
		return true
	}

	return f.allowsKey(dialogCacheKey(ch))
}

// filter returns the dialogs of chs that are in scope.
func (f *folderScope) filter(chs []UnreadChannel) []UnreadChannel {
	if f == nil {
		return chs
	}

	out := make([]UnreadChannel, 0, len(chs))
	for _, ch := range chs {
		if f.allowsDialog(ch) {
			out = append(out, ch)
		}
	}

	return out
}

// outside is the error for a chat no folder holds.
func (f *folderScope) outside(target string) error {
	return errors.Errorf("chat %q is outside the folders this server may touch: %s", target, f.label())
}

// scopeKey maps an input peer to its dialog key, with Saved Messages under
// [scopeSelfKey].
func scopeKey(p tg.InputPeerClass) (string, bool) {
	if _, ok := p.(*tg.InputPeerSelf); ok {
		return scopeSelfKey, true
	}

	return peerCacheKey(p)
}

// load fetches the folders and replaces the scope with their chats.
//
// A failed request closes the whole scope. A folder that cannot be found or
// honored is closed on its own, leaving the others open, and is reported in
// the returned error: at startup that error is fatal, later it is logged.
func (f *folderScope) load(ctx context.Context, api dialogFiltersAPI) error {
	res, err := api.MessagesGetDialogFilters(ctx)
	if err != nil {
		f.closeAll()

		return errors.Wrap(err, "messages.getDialogFilters")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	var failed []string
	for i := range f.folders {
		folder := &f.folders[i]

		filter, err := pickFolder(folder.want, res.Filters)
		if err == nil {
			err = folder.apply(filter)
		}
		if err != nil {
			folder.keys = nil
			failed = append(failed, err.Error())

			continue
		}

		f.lg.Info("Folder scope loaded",
			zap.Int("folder_id", folder.id), zap.String("folder", folder.title), zap.Int("chats", len(folder.keys)))
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}

	return nil
}

// pickFolder finds the folder named want among filters: by title first, then,
// for a numeric name, by ID. Two folders sharing the title are an error rather
// than a guess.
func pickFolder(want string, filters []tg.DialogFilterClass) (tg.DialogFilterClass, error) {
	var (
		byTitle []tg.DialogFilterClass
		titles  []string
	)
	for _, filter := range filters {
		_, title, ok := folderIdentity(filter)
		if !ok {
			continue
		}
		titles = append(titles, strconv.Quote(title))

		if strings.EqualFold(strings.TrimSpace(title), want) {
			byTitle = append(byTitle, filter)
		}
	}

	switch len(byTitle) {
	case 1:
		return byTitle[0], nil
	case 0:
	default:
		return nil, errors.Errorf("TG_FOLDER %q matches %d folders, use the numeric folder id", want, len(byTitle))
	}

	if id, err := strconv.Atoi(want); err == nil {
		for _, filter := range filters {
			if got, _, ok := folderIdentity(filter); ok && got == id {
				return filter, nil
			}
		}
	}

	sort.Strings(titles)

	return nil, errors.Errorf("TG_FOLDER %q not found, have: %s", want, strings.Join(titles, ", "))
}

// folderIdentity returns the ID and title of a folder. The built-in "all
// chats" entry has neither and reports false.
func folderIdentity(filter tg.DialogFilterClass) (id int, title string, ok bool) {
	switch v := filter.(type) {
	case *tg.DialogFilter:
		return v.ID, v.Title.Text, true
	case *tg.DialogFilterChatlist:
		return v.ID, v.Title.Text, true
	default:
		return 0, "", false
	}
}

// apply replaces the folder with the chats of filter. On error the folder is
// left as it was; the caller closes it.
func (f *scopeFolder) apply(filter tg.DialogFilterClass) error {
	var peers []tg.InputPeerClass
	switch v := filter.(type) {
	case *tg.DialogFilter:
		if v.Contacts || v.NonContacts || v.Groups || v.Broadcasts || v.Bots {
			return errors.Errorf("folder %q includes whole chat categories; "+
				"TG_FOLDER needs a folder that lists its chats one by one", v.Title.Text)
		}
		peers = append(append(peers, v.PinnedPeers...), v.IncludePeers...)
	case *tg.DialogFilterChatlist:
		peers = append(append(peers, v.PinnedPeers...), v.IncludePeers...)
	default:
		return errors.Errorf("unsupported folder type %T", filter)
	}

	keys := make(map[string]struct{}, len(peers))
	for _, p := range peers {
		if key, ok := scopeKey(p); ok {
			keys[key] = struct{}{}
		}
	}

	f.id, f.title, _ = folderIdentity(filter)
	f.keys = keys

	return nil
}

// closeAll makes the scope allow nothing.
func (f *folderScope) closeAll() {
	f.mu.Lock()
	defer f.mu.Unlock()

	for i := range f.folders {
		f.folders[i].keys = nil
	}
}

// onFilterUpdate applies a change to one folder. A nil filter means the
// folder was deleted. Folders that are not configured are ignored.
func (f *folderScope) onFilterUpdate(id int, filter tg.DialogFilterClass) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var folder *scopeFolder
	for i := range f.folders {
		if f.folders[i].id != 0 && f.folders[i].id == id {
			folder = &f.folders[i]

			break
		}
	}

	// A closed folder also takes one that carries its configured name, so that
	// recreating a deleted folder reopens it without a restart.
	if _, title, ok := folderIdentity(filter); folder == nil && ok {
		for i := range f.folders {
			if f.folders[i].keys == nil && strings.EqualFold(strings.TrimSpace(title), f.folders[i].want) {
				folder = &f.folders[i]

				break
			}
		}
	}
	if folder == nil {
		return
	}

	if filter == nil {
		folder.keys = nil
		f.lg.Error("Folder was deleted, its chats are now refused", zap.String("folder", folder.name()))

		return
	}
	if err := folder.apply(filter); err != nil {
		folder.keys = nil
		f.lg.Error("Folder is no longer usable, its chats are now refused", zap.Error(err))

		return
	}

	f.lg.Info("Folder scope updated",
		zap.Int("folder_id", folder.id), zap.String("folder", folder.title), zap.Int("chats", len(folder.keys)))
}

// reload refetches the folders, see [folderScope.load].
func (f *folderScope) reload(ctx context.Context, api dialogFiltersAPI) {
	if err := f.load(ctx, api); err != nil && ctx.Err() == nil {
		f.lg.Error("Reload folders, the affected chats are now refused", zap.Error(err))
	}
}

// run refetches the folders until ctx is done, see [scopeRefreshInterval].
func (f *folderScope) run(ctx context.Context, api dialogFiltersAPI) {
	t := time.NewTicker(scopeRefreshInterval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f.reload(ctx, api)
		}
	}
}

// registerScopeHandlers keeps the scope in step with folder edits made from
// other clients. api returns nil until the client is connected.
func registerScopeHandlers(d *tg.UpdateDispatcher, f *folderScope, api func() dialogFiltersAPI) {
	if f == nil {
		return
	}

	d.OnDialogFilter(func(_ context.Context, _ tg.Entities, u *tg.UpdateDialogFilter) error {
		filter, _ := u.GetFilter()
		f.onFilterUpdate(u.ID, filter)

		return nil
	})

	// updateDialogFilters says only that the folders changed, so refetch. Off
	// the update goroutine, which must not wait on an RPC.
	d.OnDialogFilters(func(ctx context.Context, _ tg.Entities, _ *tg.UpdateDialogFilters) error {
		if a := api(); a != nil {
			go f.reload(ctx, a)
		}

		return nil
	})
}
