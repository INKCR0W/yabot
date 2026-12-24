// Package recordlist holds what the lists of records about people in a chat have in common: paging and searching.
package recordlist

import (
	"math"
	"strconv"
	"strings"

	"github.com/INKCR0W/yabot/internal/tenant/contract"
)

// Cursor marks a row of a list that is sorted by time and ID, newest first. The next page starts after it.
type Cursor struct{ At, ID int64 }

func (c Cursor) String() string {
	return strconv.FormatInt(c.At, 10) + "." + strconv.FormatInt(c.ID, 10)
}

// ParseCursor accepts only what String returns. A blank cursor stands before every row.
func ParseCursor(s string) (Cursor, error) {
	if s == "" {
		return Cursor{math.MaxInt64, math.MaxInt64}, nil
	}
	head, tail, _ := strings.Cut(s, ".")
	at, errAt := strconv.ParseInt(head, 10, 64)
	id, errID := strconv.ParseInt(tail, 10, 64)
	cursor := Cursor{at, id}
	if errAt != nil || errID != nil || at < 0 || id <= 0 || cursor.String() != s {
		return Cursor{}, contract.ErrInvalidCursor
	}
	return cursor, nil
}

// Search returns a condition, starting with AND, on the columns name, username and user_id, and its arguments.
// It matches part of the name or username, ignoring ASCII case, or the whole user ID. A username may start with @.
// Blank text gives no condition.
func Search(text string) (condition string, args []any) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}
	username := strings.TrimPrefix(text, "@")
	if username == "" {
		username = text // An empty string is part of every username.
	}
	condition, args = `instr(lower(name), lower(?)) OR instr(lower(username), lower(?))`, []any{text, username}
	if id, err := strconv.ParseUint(text, 10, 63); err == nil {
		condition, args = condition+` OR user_id = ?`, append(args, int64(id))
	}
	return ` AND (` + condition + `)`, args
}
