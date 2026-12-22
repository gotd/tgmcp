package main

import (
	"context"
	"strings"
	"testing"

	"github.com/go-faster/errors"
	"go.uber.org/zap"

	"github.com/gotd/td/tg"
)

// fakeFilters answers messages.getDialogFilters from memory.
type fakeFilters struct {
	filters []tg.DialogFilterClass
	err     error
}

func (f *fakeFilters) MessagesGetDialogFilters(context.Context) (*tg.MessagesDialogFilters, error) {
	if f.err != nil {
		return nil, f.err
	}

	return &tg.MessagesDialogFilters{Filters: f.filters}, nil
}

func folderTitle(s string) tg.TextWithEntities {
	return tg.TextWithEntities{Text: s}
}

const scopeTestSelf = int64(777)

// agentsFolder is a folder listing one chat of every kind.
func agentsFolder() *tg.DialogFilter {
	return &tg.DialogFilter{
		ID:    5,
		Title: folderTitle("Agents"),
		PinnedPeers: []tg.InputPeerClass{
			&tg.InputPeerChannel{ChannelID: 100, AccessHash: 1},
		},
		IncludePeers: []tg.InputPeerClass{
			&tg.InputPeerUser{UserID: 200, AccessHash: 2},
			&tg.InputPeerChat{ChatID: 300},
		},
	}
}

func loadedScope(t *testing.T, want string, filters ...tg.DialogFilterClass) *folderScope {
	t.Helper()

	scope := newFolderScope(want, zap.NewNop())
	scope.setSelf(scopeTestSelf)
	if err := scope.load(context.Background(), &fakeFilters{filters: filters}); err != nil {
		t.Fatalf("load: %v", err)
	}

	return scope
}

func TestFolderScopeNilAllowsEverything(t *testing.T) {
	scope := newFolderScope("  ", zap.NewNop())
	if scope != nil {
		t.Fatal("blank TG_FOLDER must not create a scope")
	}
	if !scope.allowsInput(&tg.InputPeerUser{UserID: 1}) {
		t.Error("nil scope refused a user")
	}
	if !scope.allowsPeer(&tg.PeerChannel{ChannelID: 1}) {
		t.Error("nil scope refused a channel")
	}

	chs := []UnreadChannel{{ID: 1}}
	if got := scope.filter(chs); len(got) != 1 {
		t.Errorf("nil scope filtered dialogs: %v", got)
	}
}

func TestFolderScopeMembership(t *testing.T) {
	scope := loadedScope(t, "agents", &tg.DialogFilterDefault{}, agentsFolder())

	for _, tc := range []struct {
		name string
		peer tg.InputPeerClass
		want bool
	}{
		{"pinned channel", &tg.InputPeerChannel{ChannelID: 100}, true},
		{"included user", &tg.InputPeerUser{UserID: 200}, true},
		{"included group", &tg.InputPeerChat{ChatID: 300}, true},
		{"other channel", &tg.InputPeerChannel{ChannelID: 101}, false},
		// Same number, different namespace: a user ID must not open a channel.
		{"user id as channel", &tg.InputPeerChannel{ChannelID: 200}, false},
		{"channel id as user", &tg.InputPeerUser{UserID: 100}, false},
		{"saved messages", &tg.InputPeerSelf{}, false},
		{"self by id", &tg.InputPeerUser{UserID: scopeTestSelf}, false},
		{"empty peer", &tg.InputPeerEmpty{}, false},
	} {
		if got := scope.allowsInput(tc.peer); got != tc.want {
			t.Errorf("%s: allowsInput = %v, want %v", tc.name, got, tc.want)
		}
	}

	if !scope.allowsPeer(&tg.PeerChat{ChatID: 300}) {
		t.Error("allowsPeer refused the included group")
	}
	if scope.allowsPeer(&tg.PeerUser{UserID: 201}) {
		t.Error("allowsPeer admitted a user outside the folder")
	}

	in := UnreadChannel{ID: 100, peer: &tg.InputPeerChannel{ChannelID: 100}}
	out := UnreadChannel{ID: 101, peer: &tg.InputPeerChannel{ChannelID: 101}}
	got := scope.filter([]UnreadChannel{in, out})
	if len(got) != 1 || got[0].ID != 100 {
		t.Errorf("filter = %v, want only 100", got)
	}
}

// TestFolderScopeSavedMessages checks both spellings of Saved Messages against
// both ways a folder can list it.
func TestFolderScopeSavedMessages(t *testing.T) {
	for name, listed := range map[string]tg.InputPeerClass{
		"as self": &tg.InputPeerSelf{},
		"by id":   &tg.InputPeerUser{UserID: scopeTestSelf},
	} {
		folder := &tg.DialogFilter{ID: 5, Title: folderTitle("Agents"), IncludePeers: []tg.InputPeerClass{listed}}
		scope := loadedScope(t, "Agents", folder)

		if !scope.allowsInput(&tg.InputPeerSelf{}) {
			t.Errorf("%s: refused me", name)
		}
		if !scope.allowsInput(&tg.InputPeerUser{UserID: scopeTestSelf}) {
			t.Errorf("%s: refused own id", name)
		}
		if scope.allowsInput(&tg.InputPeerUser{UserID: 200}) {
			t.Errorf("%s: admitted another user", name)
		}
	}
}

func TestFolderScopePick(t *testing.T) {
	other := &tg.DialogFilterChatlist{
		ID:           7,
		Title:        folderTitle("Shared"),
		IncludePeers: []tg.InputPeerClass{&tg.InputPeerChannel{ChannelID: 900}},
	}

	// By numeric ID, when no title matches.
	scope := loadedScope(t, "7", agentsFolder(), other)
	if !scope.allowsInput(&tg.InputPeerChannel{ChannelID: 900}) || scope.allowsInput(&tg.InputPeerChannel{ChannelID: 100}) {
		t.Error("id 7 did not select the shared folder")
	}

	// A title wins over an ID that happens to spell the same.
	named := &tg.DialogFilter{ID: 9, Title: folderTitle("7"), IncludePeers: []tg.InputPeerClass{&tg.InputPeerChat{ChatID: 1}}}
	scope = loadedScope(t, "7", other, named)
	if !scope.allowsInput(&tg.InputPeerChat{ChatID: 1}) {
		t.Error("title \"7\" did not win over id 7")
	}

	for name, tc := range map[string]struct {
		want    string
		filters []tg.DialogFilterClass
		msg     string
	}{
		"missing":    {"Nope", []tg.DialogFilterClass{agentsFolder()}, "not found"},
		"ambiguous":  {"Agents", []tg.DialogFilterClass{agentsFolder(), agentsFolder()}, "matches 2 folders"},
		"no folders": {"Agents", []tg.DialogFilterClass{&tg.DialogFilterDefault{}}, "not found"},
	} {
		scope := newFolderScope(tc.want, zap.NewNop())
		err := scope.load(context.Background(), &fakeFilters{filters: tc.filters})
		if err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.msg)
		}
		if scope.allowsInput(&tg.InputPeerChannel{ChannelID: 100}) {
			t.Errorf("%s: scope stayed open after a failed load", name)
		}
	}
}

// TestFolderScopeRejectsCategories guards the boundary: a folder that takes
// "all groups" admits chats nobody listed.
func TestFolderScopeRejectsCategories(t *testing.T) {
	for name, mutate := range map[string]func(*tg.DialogFilter){
		"contacts":     func(f *tg.DialogFilter) { f.Contacts = true },
		"non contacts": func(f *tg.DialogFilter) { f.NonContacts = true },
		"groups":       func(f *tg.DialogFilter) { f.Groups = true },
		"broadcasts":   func(f *tg.DialogFilter) { f.Broadcasts = true },
		"bots":         func(f *tg.DialogFilter) { f.Bots = true },
	} {
		folder := agentsFolder()
		mutate(folder)

		scope := newFolderScope("Agents", zap.NewNop())
		err := scope.load(context.Background(), &fakeFilters{filters: []tg.DialogFilterClass{folder}})
		if err == nil || !strings.Contains(err.Error(), "categories") {
			t.Errorf("%s: err = %v, want a categories error", name, err)
		}
		if scope.allowsInput(&tg.InputPeerChannel{ChannelID: 100}) {
			t.Errorf("%s: scope is open", name)
		}
	}
}

func TestFolderScopeFailsClosed(t *testing.T) {
	scope := loadedScope(t, "Agents", agentsFolder())
	listed := &tg.InputPeerChannel{ChannelID: 100}

	// A failed refetch closes a scope that was open.
	scope.reload(context.Background(), &fakeFilters{err: errors.New("boom")})
	if scope.allowsInput(listed) {
		t.Fatal("scope stayed open after a failed reload")
	}

	// And a good one reopens it.
	scope.reload(context.Background(), &fakeFilters{filters: []tg.DialogFilterClass{agentsFolder()}})
	if !scope.allowsInput(listed) {
		t.Fatal("scope stayed closed after a good reload")
	}
}

func TestFolderScopeUpdates(t *testing.T) {
	scope := loadedScope(t, "Agents", agentsFolder())
	listed := &tg.InputPeerChannel{ChannelID: 100}
	added := &tg.InputPeerChannel{ChannelID: 101}

	// Another folder changing is none of the scope's business.
	scope.onFilterUpdate(6, &tg.DialogFilter{ID: 6, Title: folderTitle("Other"), IncludePeers: []tg.InputPeerClass{added}})
	if scope.allowsInput(added) || !scope.allowsInput(listed) {
		t.Fatal("an unrelated folder changed the scope")
	}

	// An edit replaces the list: what was removed is refused at once.
	edited := agentsFolder()
	edited.PinnedPeers = nil
	edited.IncludePeers = []tg.InputPeerClass{added}
	scope.onFilterUpdate(5, edited)
	if !scope.allowsInput(added) || scope.allowsInput(listed) {
		t.Fatal("edit was not applied")
	}

	// A rename is followed by ID.
	edited.Title = folderTitle("Renamed")
	scope.onFilterUpdate(5, edited)
	if !scope.allowsInput(added) {
		t.Fatal("rename closed the scope")
	}

	// Turning it into a category folder closes it.
	wide := agentsFolder()
	wide.Groups = true
	scope.onFilterUpdate(5, wide)
	if scope.allowsInput(listed) || scope.allowsInput(added) {
		t.Fatal("category folder left the scope open")
	}

	// Deletion closes it.
	scope.onFilterUpdate(5, agentsFolder())
	scope.onFilterUpdate(5, nil)
	if scope.allowsInput(listed) {
		t.Fatal("deleted folder left the scope open")
	}

	// A closed scope takes back a folder with the configured name, under a new
	// ID, but not one with some other name.
	scope.onFilterUpdate(8, &tg.DialogFilter{ID: 8, Title: folderTitle("Other"), IncludePeers: []tg.InputPeerClass{added}})
	if scope.allowsInput(added) {
		t.Fatal("closed scope adopted an unrelated folder")
	}

	recreated := agentsFolder()
	recreated.ID = 9
	scope.onFilterUpdate(9, recreated)
	if !scope.allowsInput(listed) {
		t.Fatal("recreated folder did not reopen the scope")
	}
}

// TestResolvePeerScoped covers the choke point every chat-taking tool goes
// through.
func TestResolvePeerScoped(t *testing.T) {
	cache := newDialogCache(nil, zap.NewNop())
	cache.set(UnreadChannel{ID: 100, Title: "in", Username: "inside", Type: typeChannel, peer: &tg.InputPeerChannel{ChannelID: 100, AccessHash: 1}})
	cache.set(UnreadChannel{ID: 101, Title: "out", Username: "outside", Type: typeChannel, peer: &tg.InputPeerChannel{ChannelID: 101, AccessHash: 1}})

	srv := &server{cache: cache, scope: loadedScope(t, "Agents", agentsFolder())}
	ctx := context.Background()

	for _, target := range []string{"100", "@inside", " inside "} {
		if _, err := srv.resolvePeer(ctx, target); err != nil {
			t.Errorf("resolvePeer(%q): %v", target, err)
		}
	}
	for _, target := range []string{"101", "@outside", "me", "self"} {
		_, err := srv.resolvePeer(ctx, target)
		if err == nil || !strings.Contains(err.Error(), "outside the folders") {
			t.Errorf("resolvePeer(%q) err = %v, want an outside-folder error", target, err)
		}
	}

	// The unscoped path is what the attribution bot relies on.
	if _, err := srv.resolvePeerUnscoped(ctx, "101"); err != nil {
		t.Errorf("resolvePeerUnscoped: %v", err)
	}

	// Without a scope nothing changes.
	srv.scope = nil
	if _, err := srv.resolvePeer(ctx, "me"); err != nil {
		t.Errorf("unscoped server refused me: %v", err)
	}
}

// TestListingToolsScoped covers the tools that read the dialog cache directly
// and so never reach resolvePeer.
func TestListingToolsScoped(t *testing.T) {
	cache := newDialogCache(nil, zap.NewNop())
	cache.set(UnreadChannel{ID: 100, Title: "in", UnreadCount: 3, Type: typeChannel, peer: &tg.InputPeerChannel{ChannelID: 100, AccessHash: 1}})
	cache.set(UnreadChannel{ID: 101, Title: "out", UnreadCount: 4, Type: typeChannel, peer: &tg.InputPeerChannel{ChannelID: 101, AccessHash: 1}})

	srv := &server{cache: cache, scope: loadedScope(t, "Agents", agentsFolder())}
	ctx := context.Background()

	_, unread, err := srv.handleListChannels(ctx, nil, listChannelsInput{})
	if err != nil {
		t.Fatalf("list_unread_channels: %v", err)
	}
	if len(unread.Channels) != 1 || unread.Channels[0].ID != 100 {
		t.Errorf("list_unread_channels = %v, want only 100", unread.Channels)
	}

	_, chats, err := srv.handleListChats(ctx, nil, listChatsInput{})
	if err != nil {
		t.Fatalf("list_chats: %v", err)
	}
	if len(chats.Chats) != 1 || chats.Chats[0].ID != 100 || chats.TotalMatched != 1 {
		t.Errorf("list_chats = %v (total %d), want only 100", chats.Chats, chats.TotalMatched)
	}

	_, _, err = srv.handleReadChannel(ctx, nil, readChannelInput{Channel: "101"})
	if err == nil || !strings.Contains(err.Error(), "outside the folders") {
		t.Errorf("read_channel_unread err = %v, want an outside-folder error", err)
	}
}

// familyFolder is a second folder, sharing no chat with [agentsFolder].
func familyFolder() *tg.DialogFilter {
	return &tg.DialogFilter{
		ID:    6,
		Title: folderTitle("Family"),
		IncludePeers: []tg.InputPeerClass{
			&tg.InputPeerUser{UserID: 400, AccessHash: 4},
			&tg.InputPeerSelf{},
		},
	}
}

func TestFolderScopeList(t *testing.T) {
	// Blank entries and repeats are dropped, case-insensitively.
	scope := newFolderScope(" Agents ,, family,AGENTS, ", zap.NewNop())
	if got := scope.label(); got != `"Agents", "family"` {
		t.Fatalf("label = %s", got)
	}
	if newFolderScope(" , ,", zap.NewNop()) != nil {
		t.Fatal("a list of blanks must not create a scope")
	}
}

// TestFolderScopeUnion checks that a chat is in scope when any folder has it.
func TestFolderScopeUnion(t *testing.T) {
	scope := loadedScope(t, "Agents, 6", agentsFolder(), familyFolder())

	for _, p := range []tg.InputPeerClass{
		&tg.InputPeerChannel{ChannelID: 100},
		&tg.InputPeerUser{UserID: 400},
		&tg.InputPeerSelf{},
		&tg.InputPeerUser{UserID: scopeTestSelf},
	} {
		if !scope.allowsInput(p) {
			t.Errorf("refused %T %v", p, p)
		}
	}
	if scope.allowsInput(&tg.InputPeerUser{UserID: 401}) {
		t.Error("admitted a user in neither folder")
	}
	if got := scope.label(); got != `"Agents", "Family"` {
		t.Errorf("label = %s", got)
	}
}

// TestFolderScopePartialFailure checks that one bad folder is reported, and
// closed, without taking the others down or lending them its chats.
func TestFolderScopePartialFailure(t *testing.T) {
	ctx := context.Background()
	inAgents := &tg.InputPeerChannel{ChannelID: 100}
	inFamily := &tg.InputPeerUser{UserID: 400}

	scope := newFolderScope("Agents,Family", zap.NewNop())
	err := scope.load(ctx, &fakeFilters{filters: []tg.DialogFilterClass{agentsFolder()}})
	if err == nil || !strings.Contains(err.Error(), `"Family" not found`) {
		t.Fatalf("err = %v, want Family not found", err)
	}
	if !scope.allowsInput(inAgents) || scope.allowsInput(inFamily) {
		t.Fatal("a missing folder changed what the present one allows")
	}

	// Both load, then one turns into a category folder.
	if err := scope.load(ctx, &fakeFilters{filters: []tg.DialogFilterClass{agentsFolder(), familyFolder()}}); err != nil {
		t.Fatalf("load: %v", err)
	}
	wide := familyFolder()
	wide.Contacts = true
	scope.onFilterUpdate(6, wide)
	if !scope.allowsInput(inAgents) || scope.allowsInput(inFamily) {
		t.Fatal("a category folder was not closed on its own")
	}

	// Deleting one leaves the other, and a failed request closes both.
	scope.onFilterUpdate(6, familyFolder())
	scope.onFilterUpdate(5, nil)
	if scope.allowsInput(inAgents) || !scope.allowsInput(inFamily) {
		t.Fatal("deleting one folder did not leave exactly the other")
	}

	scope.reload(ctx, &fakeFilters{err: errors.New("boom")})
	if scope.allowsInput(inFamily) {
		t.Fatal("scope stayed open after a failed reload")
	}
}
