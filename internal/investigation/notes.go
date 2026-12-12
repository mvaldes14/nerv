package investigation

import (
	"errors"
	"time"
)

const MaxNoteBytes = 16 * 1024

var ErrNoteNotFound = errors.New("investigation note not found")

// Note is operator-authored and is kept separate from generated findings.
type Note struct {
	ID        string     `json:"id"`
	Markdown  string     `json:"markdown"`
	CreatedAt time.Time  `json:"created_at"`
	EditedAt  *time.Time `json:"edited_at"`
}
