package main

import (
	"context"
	"testing"

	boltstor "github.com/gotd/contrib/bbolt"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
	"go.etcd.io/bbolt"
)

type sourceDialogs func(*tg.MessagesGetDialogsRequest) tg.MessagesDialogsClass

func (f sourceDialogs) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	output.(*tg.MessagesDialogsBox).Dialogs = f(input.(*tg.MessagesGetDialogsRequest))
	return nil
}

func TestPrepareSourcesRefreshesArchivedChannel(t *testing.T) {
	t.Chdir(t.TempDir())
	database, err := db.SetupDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	if err := db.SaveChat(&tg.Channel{ID: 42, AccessHash: 1}, database); err != nil {
		t.Fatal(err)
	}

	api := archivedDialogs(t)
	store, err := bbolt.Open("updates.db", 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	checkpoints := boltstor.NewStateStorage(store)
	if err := checkpoints.SetChannelPts(t.Context(), 1, 42, 3); err != nil {
		t.Fatal(err)
	}
	runtime := &TelegramRuntime{api: tg.NewClient(api), updatesDB: store}
	sources := []tg.InputPeerChannel{{ChannelID: 42}}
	if err := prepareSources(t.Context(), runtime, database, sources, 1); err != nil {
		t.Fatal(err)
	}
	checkSourceState(t, store)
	chats, err := db.GetOnlySavedChats(append(sources, tg.InputPeerChannel{ChannelID: 10}), database)
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 1 || chats[0].ID != 42 || chats[0].AccessHash != 99 {
		t.Fatalf("unexpected saved sources: %+v", chats)
	}
}

func archivedDialogs(t *testing.T) sourceDialogs {
	t.Helper()
	return func(req *tg.MessagesGetDialogsRequest) tg.MessagesDialogsClass {
		if req.FolderID == 0 {
			return &tg.MessagesDialogs{}
		}
		if req.FolderID != 1 {
			t.Fatalf("unexpected folder %d", req.FolderID)
		}
		if req.OffsetID == 0 {
			peer := &tg.PeerChannel{ChannelID: 10}
			return &tg.MessagesDialogsSlice{
				Count:    2,
				Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: peer, TopMessage: 5}},
				Messages: []tg.MessageClass{&tg.Message{ID: 5, Date: 6, PeerID: peer}},
				Chats:    []tg.ChatClass{&tg.Channel{ID: 10, AccessHash: 7}},
			}
		}
		if req.OffsetID != 5 || req.OffsetDate != 6 {
			t.Fatalf("unexpected offset %d/%d", req.OffsetID, req.OffsetDate)
		}
		return &tg.MessagesDialogs{
			Dialogs: []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 42}, Pts: 9}},
			Chats:   []tg.ChatClass{&tg.Channel{ID: 42, AccessHash: 99}},
		}
	}
}

func checkSourceState(t *testing.T, store *bbolt.DB) {
	t.Helper()
	checkpoints := boltstor.NewStateStorage(store)
	if pts, ok, err := checkpoints.GetChannelPts(t.Context(), 1, 42); err != nil || !ok || pts != 3 {
		t.Fatalf("overwrote pts: %d %v", pts, err)
	}
	if hash, ok, err := boltstor.NewAccessHasher(store).GetChannelAccessHash(t.Context(), 1, 42); err != nil || !ok || hash != 99 {
		t.Fatalf("hash: %d %v", hash, err)
	}
}

func TestPrepareSourcesUnavailable(t *testing.T) {
	for name, page := range map[string]*tg.MessagesDialogs{
		"missing": {},
		"forbidden": {
			Dialogs: []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 42}, Pts: 9}},
			Chats:   []tg.ChatClass{&tg.ChannelForbidden{ID: 42, AccessHash: 99}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := sourceDialogs(func(*tg.MessagesGetDialogsRequest) tg.MessagesDialogsClass { return page })
			runtime := &TelegramRuntime{api: tg.NewClient(api)}
			err := prepareSources(t.Context(), runtime, nil, []tg.InputPeerChannel{{ChannelID: 42}}, 1)
			if err == nil {
				t.Fatal("expected source error")
			}
		})
	}
}
