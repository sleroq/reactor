package db

import (
	"database/sql"

	"github.com/go-faster/errors"
)

type IgnoredUser struct {
	ID             int64
	Name, Username string
}

func setupIgnoredUsers(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS ignored_users (
		userId INTEGER PRIMARY KEY,
		name TEXT NOT NULL DEFAULT '',
		username TEXT NOT NULL DEFAULT '',
		addedAt INTEGER NOT NULL DEFAULT (unixepoch())
	)`)
	if err != nil {
		return errors.Errorf("creating ignored_users: %w", err)
	}
	return runBackfillOnce(db, "ignored-users:seed:v1", func(tx *sql.Tx) error {
		return ignoreUser(tx, IgnoredUser{ID: 6791448319, Name: "Vian", Username: "V_an96bot"})
	})
}

func SetUserIgnored(database *sql.DB, user IgnoredUser, ignored bool) error {
	if !ignored {
		_, err := database.Exec(`DELETE FROM ignored_users WHERE userId=?`, user.ID)
		if err != nil {
			return errors.Errorf("removing ignored user: %w", err)
		}
		return nil
	}
	tx, err := database.Begin()
	if err != nil {
		return errors.Errorf("starting user ignore: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := ignoreUser(tx, user); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errors.Errorf("committing user ignore: %w", err)
	}
	return nil
}

func ignoreUser(tx *sql.Tx, user IgnoredUser) error {
	_, err := tx.Exec(`INSERT INTO ignored_users(userId,name,username) VALUES(?,?,?)
		ON CONFLICT(userId) DO UPDATE SET
			name=coalesce(nullif(excluded.name,''),ignored_users.name),
			username=coalesce(nullif(excluded.username,''),ignored_users.username)`,
		user.ID, user.Name, user.Username)
	if err != nil {
		return errors.Errorf("saving ignored user: %w", err)
	}
	_, err = tx.Exec(`DELETE FROM reply_scores WHERE EXISTS (
		SELECT 1 FROM messages m WHERE m.chatId=reply_scores.chatId
		AND m.id=reply_scores.messageId AND m.userId=?)`, user.ID)
	if err != nil {
		return errors.Errorf("deleting ignored user's reply scores: %w", err)
	}
	return nil
}

func IgnoredUsers(database *sql.DB) ([]IgnoredUser, error) {
	rows, err := database.Query(`SELECT userId,name,username FROM ignored_users ORDER BY name COLLATE NOCASE,userId`)
	if err != nil {
		return nil, errors.Errorf("querying ignored users: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var users []IgnoredUser
	for rows.Next() {
		var user IgnoredUser
		if err := rows.Scan(&user.ID, &user.Name, &user.Username); err != nil {
			return nil, errors.Errorf("scanning ignored user: %w", err)
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Errorf("iterating ignored users: %w", err)
	}
	return users, nil
}

func LoadIgnoredUserIDs(database scoreReader) (map[int64]bool, error) {
	rows, err := database.Query(`SELECT userId FROM ignored_users`)
	if err != nil {
		return nil, errors.Errorf("querying ignored user IDs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, errors.Errorf("scanning ignored user ID: %w", err)
		}
		ids[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Errorf("iterating ignored user IDs: %w", err)
	}
	return ids, nil
}

func AffectedParentsForUser(database *sql.DB, userID int64) (map[int64][]int, error) {
	rows, err := database.Query(`
		WITH votes AS (
			SELECT chatId, messageId FROM reactions WHERE userId=?1
			UNION
			SELECT chatId, replyTo FROM messages WHERE userId=?1 AND replyTo>0
		)
		SELECT DISTINCT r.chatId, r.messageId FROM votes v
		LEFT JOIN messages m ON m.chatId=v.chatId AND m.id=v.messageId
		JOIN message_ratings r ON r.chatId=v.chatId AND r.messageId=CASE WHEN m.groupedId!=0 THEN
			(SELECT min(id) FROM messages WHERE chatId=m.chatId AND groupedId=m.groupedId)
			ELSE v.messageId END
		ORDER BY 1,2`, userID)
	if err != nil {
		return nil, errors.Errorf("querying affected parents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	parents := make(map[int64][]int)
	for rows.Next() {
		var chatID int64
		var id int
		if err := rows.Scan(&chatID, &id); err != nil {
			return nil, errors.Errorf("scanning affected parent: %w", err)
		}
		parents[chatID] = append(parents[chatID], id)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Errorf("iterating affected parents: %w", err)
	}
	return parents, nil
}
