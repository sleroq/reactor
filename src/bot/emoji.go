package bot

import (
	"context"
	"net/http"
	"sync"

	"github.com/go-faster/errors"
	"github.com/gotd/td/tg"
)

const maxPreviewSize = 256 * 1024

type customEmoji struct {
	alt string
	doc *tg.Document
}

type customEmojiCache struct {
	mu      sync.Mutex
	byDocID map[int64]customEmoji
}

func newCustomEmojiCache() *customEmojiCache {
	return &customEmojiCache{byDocID: make(map[int64]customEmoji)}
}

func (b *Bot) customEmojis(ctx context.Context, ids []int64) (map[int64]customEmoji, error) {
	resolved := make(map[int64]customEmoji, len(ids))
	var missing []int64
	seen := make(map[int64]bool, len(ids))
	c := b.emojiCache
	c.mu.Lock()
	for _, id := range ids {
		if emoji, ok := c.byDocID[id]; ok {
			resolved[id] = emoji
		} else if !seen[id] {
			seen[id] = true
			missing = append(missing, id)
		}
	}
	c.mu.Unlock()
	if len(missing) == 0 {
		return resolved, nil
	}

	documents, err := b.api.MessagesGetCustomEmojiDocuments(ctx, missing)
	if err != nil {
		return nil, errors.Errorf("getting custom emoji documents: %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, document := range documents {
		doc, ok := document.(*tg.Document)
		if !ok {
			continue
		}
		for _, attribute := range doc.Attributes {
			if custom, ok := attribute.(*tg.DocumentAttributeCustomEmoji); ok {
				emoji := customEmoji{alt: custom.Alt, doc: doc}
				c.byDocID[doc.ID] = emoji
				resolved[doc.ID] = emoji
				break
			}
		}
	}
	return resolved, nil
}

// GetCustomEmoji returns the base emoji associated with each custom emoji document.
func (b *Bot) GetCustomEmoji(ctx context.Context, documentIDs []int64) (map[int64]string, error) {
	emojis, err := b.customEmojis(ctx, documentIDs)
	if err != nil {
		return nil, err
	}
	alts := make(map[int64]string, len(emojis))
	for id, emoji := range emojis {
		alts[id] = emoji.alt
	}
	return alts, nil
}

func (b *Bot) GetCustomEmojiPreview(ctx context.Context, documentID int64) (string, []byte, string, error) {
	emojis, err := b.customEmojis(ctx, []int64{documentID})
	if err != nil {
		return "", nil, "", err
	}
	emoji, ok := emojis[documentID]
	if !ok {
		return "", nil, "", nil
	}
	data, err := b.previewBytes(ctx, emoji.doc)
	if err != nil {
		return emoji.alt, nil, "", err
	}
	mime := http.DetectContentType(data)
	if !previewImage(mime) {
		return emoji.alt, nil, "", nil
	}
	return emoji.alt, data, mime, nil
}

func previewImage(mime string) bool {
	switch mime {
	case "image/webp", "image/png", "image/jpeg", "image/gif":
		return true
	default:
		return false
	}
}

func (b *Bot) previewBytes(ctx context.Context, doc *tg.Document) ([]byte, error) {
	if previewImage(doc.MimeType) && doc.Size <= maxPreviewSize {
		return b.downloadPreview(ctx, doc.AsInputDocumentFileLocation(""), doc.Size)
	}
	switch t := largestStaticThumb(doc.Thumbs).(type) {
	case *tg.PhotoCachedSize:
		return t.Bytes, nil
	case *tg.PhotoSize:
		return b.downloadPreview(ctx, doc.AsInputDocumentFileLocation(t.Type), int64(t.Size))
	default:
		return nil, nil
	}
}

func largestStaticThumb(thumbs []tg.PhotoSizeClass) tg.PhotoSizeClass {
	var largest tg.PhotoSizeClass
	maxArea := -1
	for _, thumb := range thumbs {
		var area int
		switch t := thumb.(type) {
		case *tg.PhotoCachedSize:
			if len(t.Bytes) == 0 || len(t.Bytes) > maxPreviewSize {
				continue
			}
			area = t.W * t.H
		case *tg.PhotoSize:
			if t.Size > maxPreviewSize {
				continue
			}
			area = t.W * t.H
		default:
			continue
		}
		if area > maxArea {
			largest, maxArea = thumb, area
		}
	}
	return largest
}

func (b *Bot) downloadPreview(ctx context.Context, location *tg.InputDocumentFileLocation, size int64) ([]byte, error) {
	const chunkSize = 64 * 1024
	var data []byte
	for len(data) < maxPreviewSize {
		result, err := b.api.UploadGetFile(ctx, &tg.UploadGetFileRequest{
			Location: location,
			Offset:   int64(len(data)),
			Limit:    chunkSize,
		})
		if err != nil {
			return nil, errors.Errorf("downloading custom emoji preview: %w", err)
		}
		file, ok := result.(*tg.UploadFile)
		if !ok || len(file.Bytes) > chunkSize {
			return nil, nil
		}
		data = append(data, file.Bytes...)
		if len(file.Bytes) < chunkSize || (size > 0 && int64(len(data)) >= size) {
			break
		}
	}
	return data, nil
}
