package bot

import (
	"slices"
	"testing"

	"github.com/gotd/td/tg"
)

func TestForwardedIDs(t *testing.T) {
	dest := &tg.InputPeerChannel{ChannelID: 10}
	post := func(channel int64, id int) tg.UpdateClass {
		return &tg.UpdateNewChannelMessage{Message: &tg.Message{PeerID: &tg.PeerChannel{ChannelID: channel}, ID: id}}
	}
	for _, tc := range []struct {
		name    string
		updates tg.UpdatesClass
		want    []int
	}{
		{"random IDs", &tg.Updates{Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{RandomID: 2, ID: 77},
			&tg.UpdateMessageID{RandomID: 3, ID: 12},
			&tg.UpdateMessageID{RandomID: 1, ID: 75}, post(10, 4),
		}}, []int{75, 77}},
		{"album with partial mapping", &tg.UpdatesCombined{Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{RandomID: 2, ID: 77}, post(10, 77), post(11, 12), post(10, 75),
		}}, []int{75, 77}},
		{"channel post", &tg.UpdateShort{Update: post(10, 30)}, []int{30}},
		{"missing ID", &tg.UpdateShort{Update: &tg.UpdateMessageID{RandomID: 1, ID: -1}}, nil},
		{"omitted updates", &tg.UpdatesTooLong{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := forwardedIDs(tc.updates, dest, []int64{1, 2}); !slices.Equal(got, tc.want) {
				t.Fatalf("IDs = %v, want %v", got, tc.want)
			}
		})
	}
}
