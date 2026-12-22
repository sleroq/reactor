package main

import (
	"context"
	"database/sql"
	"maps"
	"slices"

	"github.com/go-faster/errors"
	boltstor "github.com/gotd/contrib/bbolt"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
	"github.com/sleroq/reactor/src/db"
)

func prepareSources(ctx context.Context, runtime *TelegramRuntime, database *sql.DB, sources []tg.InputPeerChannel, selfID int64) error {
	pending := make(map[int64]bool, len(sources))
	for _, source := range sources {
		pending[source.ChannelID] = true
	}

	const archive = 1
	for _, folder := range []int{0, archive} {
		iter := dialogs.NewQueryBuilder(runtime.api).GetDialogs().FolderID(folder).Iter()
		for len(pending) > 0 && iter.Next(ctx) {
			elem := iter.Value()
			dialog, peer := sourceChannel(elem.Dialog)
			if peer == nil || !pending[peer.ChannelID] {
				continue
			}
			channel, _ := elem.Entities.Channel(peer.ChannelID)
			if err := prepareSource(ctx, runtime, database, channel, dialog.Pts, selfID); err != nil {
				return errors.Errorf("preparing source channel %d: %w", peer.ChannelID, err)
			}
			delete(pending, peer.ChannelID)
		}
		if err := iter.Err(); err != nil {
			return errors.Errorf("listing dialogs in folder %d: %w", folder, err)
		}
		if len(pending) == 0 {
			return nil
		}
	}
	return errors.Errorf("source channels not found in dialogs: %v", slices.Sorted(maps.Keys(pending)))
}

func sourceChannel(d tg.DialogClass) (*tg.Dialog, *tg.PeerChannel) {
	dialog, ok := d.(*tg.Dialog)
	if !ok {
		return nil, nil
	}
	peer, _ := dialog.Peer.(*tg.PeerChannel)
	return dialog, peer
}

func prepareSource(ctx context.Context, runtime *TelegramRuntime, database *sql.DB, channel *tg.Channel, pts int, selfID int64) error {
	if channel == nil || channel.Min || channel.Left || channel.AccessHash == 0 {
		return errors.New("channel inaccessible")
	}
	if pts <= 0 {
		return errors.New("missing dialog pts")
	}
	if err := db.SaveChat(channel, database); err != nil {
		return err
	}
	// TrackChannel before Run queues work without returning storage errors.
	// Seed the same stores Run reads, refreshing the hash but never replacing
	// an existing checkpoint with a newer dialog pts.
	hashes := boltstor.NewAccessHasher(runtime.updatesDB)
	if err := hashes.SetChannelAccessHash(ctx, selfID, channel.ID, channel.AccessHash); err != nil {
		return err
	}
	checkpoints := boltstor.NewStateStorage(runtime.updatesDB)
	_, found, err := checkpoints.GetChannelPts(ctx, selfID, channel.ID)
	if err != nil || found {
		return err
	}
	return checkpoints.SetChannelPts(ctx, selfID, channel.ID, pts)
}
