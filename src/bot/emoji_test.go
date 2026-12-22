package bot

import (
	"bytes"
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

type emojiRPC struct {
	t       *testing.T
	doc     *tg.Document
	file    []byte
	thumb   string
	fetched bool
}

func (rpc *emojiRPC) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	switch req := input.(type) {
	case *tg.MessagesGetCustomEmojiDocumentsRequest:
		if rpc.fetched || len(req.DocumentID) != 1 || req.DocumentID[0] != rpc.doc.ID {
			rpc.t.Fatalf("unexpected document request: %v", req.DocumentID)
		}
		rpc.fetched = true
		output.(*tg.DocumentClassVector).Elems = []tg.DocumentClass{rpc.doc}
	case *tg.UploadGetFileRequest:
		output.(*tg.UploadFileBox).File = rpc.getFile(req)
	default:
		rpc.t.Fatalf("unexpected RPC: %T", req)
	}
	return nil
}

func (rpc *emojiRPC) getFile(req *tg.UploadGetFileRequest) *tg.UploadFile {
	loc := req.Location.(*tg.InputDocumentFileLocation)
	if rpc.file == nil || loc.ID != rpc.doc.ID || loc.ThumbSize != rpc.thumb || req.Limit <= 0 || req.Offset+int64(req.Limit) > maxPreviewSize {
		rpc.t.Fatalf("unexpected file request: %v", req)
	}
	end := min(len(rpc.file), int(req.Offset)+req.Limit)
	return &tg.UploadFile{Bytes: rpc.file[req.Offset:end]}
}

func TestCustomEmojiPreview(t *testing.T) {
	gif := []byte("GIF89a")
	png := make([]byte, maxPreviewSize)
	copy(png, "\x89PNG\r\n\x1a\n")
	inline := &tg.PhotoCachedSize{W: 80, H: 80, Bytes: gif}

	for _, tc := range []struct {
		name  string
		doc   tg.Document
		file  []byte
		thumb string
		want  []byte
		mime  string
	}{
		{
			name: "small static document",
			doc:  tg.Document{MimeType: "image/webp", Size: int64(len(gif)), Thumbs: []tg.PhotoSizeClass{inline}},
			file: gif, want: gif, mime: "image/gif",
		},
		{
			name: "animated sticker with inline thumb",
			doc:  tg.Document{MimeType: "video/webm", Thumbs: []tg.PhotoSizeClass{&tg.PhotoSize{W: 32, H: 32}, inline}},
			want: gif, mime: "image/gif",
		},
		{
			name: "large document with remote thumb",
			doc: tg.Document{
				MimeType: "image/png", Size: maxPreviewSize + 1,
				Thumbs: []tg.PhotoSizeClass{inline, &tg.PhotoSize{W: 128, H: 128, Type: "m", Size: len(png)}},
			},
			file: png, thumb: "m", want: png, mime: "image/png",
		},
		{name: "reject non-image", doc: tg.Document{MimeType: "image/jpeg", Size: 4}, file: []byte("text")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.doc.ID = 42
			tc.doc.Attributes = []tg.DocumentAttributeClass{&tg.DocumentAttributeCustomEmoji{Alt: "👤"}}
			rpc := &emojiRPC{t: t, doc: &tc.doc, file: tc.file, thumb: tc.thumb}
			bot := New(tg.NewClient(rpc))

			alts, err := bot.GetCustomEmoji(t.Context(), []int64{42, 42})
			if err != nil || alts[42] != "👤" {
				t.Fatalf("GetCustomEmoji: %v, %v", alts, err)
			}

			alt, data, mime, err := bot.GetCustomEmojiPreview(t.Context(), 42)
			if err != nil || alt != "👤" || !bytes.Equal(data, tc.want) || mime != tc.mime {
				t.Fatalf("preview: %q, %d bytes, %q, %v", alt, len(data), mime, err)
			}
		})
	}
}
