package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mvaldes14/nerv/internal/investigation"
)

func (p *Postgres) CreateNote(ctx context.Context, incidentID, markdown string) (investigation.Note, error) {
	note, err := scanNote(p.pool.QueryRow(ctx, `
INSERT INTO nerv.investigation_notes (incident_id, id, markdown)
VALUES ($1, $2, $3)
RETURNING id, markdown, created_at, edited_at`, incidentID, uuid.NewString(), markdown))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return investigation.Note{}, investigation.ErrNoteNotFound
	}
	if err != nil {
		return investigation.Note{}, fmt.Errorf("create investigation note: %w", err)
	}
	return note, nil
}

func (p *Postgres) UpdateNote(ctx context.Context, incidentID, noteID, markdown string) (investigation.Note, error) {
	note, err := scanNote(p.pool.QueryRow(ctx, `
UPDATE nerv.investigation_notes SET markdown = $3, edited_at = clock_timestamp()
WHERE incident_id = $1 AND id = $2
RETURNING id, markdown, created_at, edited_at`, incidentID, noteID, markdown))
	if errors.Is(err, pgx.ErrNoRows) {
		return investigation.Note{}, investigation.ErrNoteNotFound
	}
	if err != nil {
		return investigation.Note{}, fmt.Errorf("update investigation note: %w", err)
	}
	return note, nil
}

func (p *Postgres) DeleteNote(ctx context.Context, incidentID, noteID string) error {
	tag, err := p.pool.Exec(ctx, `DELETE FROM nerv.investigation_notes WHERE incident_id = $1 AND id = $2`, incidentID, noteID)
	if err != nil {
		return fmt.Errorf("delete investigation note: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return investigation.ErrNoteNotFound
	}
	return nil
}

func scanNote(row pgx.Row) (investigation.Note, error) {
	var note investigation.Note
	err := row.Scan(&note.ID, &note.Markdown, &note.CreatedAt, &note.EditedAt)
	return note, err
}
