package db

import (
	"database/sql"
	"encoding/json"

	"github.com/go-faster/errors"
)

// Keep the original rows for album identity and forwarding history. A deletion
// can arrive before the corresponding message from a history page.
func setupDeletions(db *sql.DB) error {
	_, err := db.Exec(`
CREATE TABLE IF NOT EXISTS deleted_messages (
 chatId INTEGER NOT NULL, messageId INTEGER NOT NULL,
 PRIMARY KEY(chatId,messageId));
CREATE VIEW IF NOT EXISTS live_messages AS
 SELECT m.* FROM messages m WHERE NOT EXISTS (
  SELECT 1 FROM deleted_messages d WHERE d.chatId=m.chatId AND d.messageId=m.id);
CREATE TRIGGER IF NOT EXISTS on_message_deleted AFTER INSERT ON deleted_messages BEGIN
 DELETE FROM rating_queue WHERE chatId=NEW.chatId AND messageId=NEW.messageId;
 DELETE FROM pending_deliveries WHERE chatId=NEW.chatId AND messageId=NEW.messageId;
 DELETE FROM held_posts WHERE chatId=NEW.chatId AND messageId=NEW.messageId;
 DELETE FROM reply_scores WHERE chatId=NEW.chatId AND messageId=NEW.messageId;
 INSERT OR REPLACE INTO rating_queue(chatId,messageId,due)
  SELECT p.chatId,p.id,unixepoch() FROM messages r
  JOIN live_messages p ON p.chatId=r.chatId AND p.id=r.replyTo
  WHERE r.chatId=NEW.chatId AND r.id=NEW.messageId AND r.replyTo>0;
END;`)
	return err
}

func DeleteMessages(db *sql.DB, chatID int64, ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	batch, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO deleted_messages(chatId,messageId)
 SELECT ?,value FROM json_each(?) WHERE value>0 ON CONFLICT DO NOTHING`, chatID, string(batch))
	if err != nil {
		return errors.Errorf("recording deletions in chat %d: %w", chatID, err)
	}
	return nil
}
