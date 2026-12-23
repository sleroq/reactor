package db

import "database/sql"

type QuoteChannel struct {
	ID              int64
	Title, Username string
}

func SetChannelQuoted(db *sql.DB, channel QuoteChannel, quoted bool) error {
	if !quoted {
		_, err := db.Exec(`delete from quote_channels where channelId = ?`, channel.ID)
		return err
	}
	_, err := db.Exec(`insert into quote_channels(channelId,title,username) values (?,?,?)
 on conflict(channelId) do update set title=excluded.title, username=excluded.username
 where excluded.title <> ''`, channel.ID, channel.Title, channel.Username)
	return err
}

func QuotedChannels(db *sql.DB) ([]QuoteChannel, error) {
	rows, err := db.Query(`select channelId,title,username from quote_channels order by title collate nocase,channelId`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var channels []QuoteChannel
	for rows.Next() {
		var c QuoteChannel
		if err := rows.Scan(&c.ID, &c.Title, &c.Username); err != nil {
			return nil, err
		}
		channels = append(channels, c)
	}
	return channels, rows.Err()
}
